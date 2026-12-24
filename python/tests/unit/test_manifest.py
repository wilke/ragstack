"""Unit tests for manifest building."""
from pathlib import Path

import pytest

from ragstack.ingestion.loaders import (
    LoaderError,
    TextFileLoader,
    UploadStagingError,
    confine_path_source,
)
from ragstack.ingestion.manifest import build_manifest


def test_single_file_manifest(tmp_path: Path):
    f = tmp_path / "a.txt"
    f.write_text("hi", encoding="utf-8")
    m = build_manifest(str(f))
    assert len(m) == 1
    assert m.items[0].source == str(f)


def test_item_id_matches_loader_doc_id(tmp_path: Path):
    # The manifest item_id must equal the document id the loader assigns, so
    # checkpoints/KG re-runs address the same id the vector store stores under.
    f = tmp_path / "a.txt"
    f.write_text("hello", encoding="utf-8")
    item = build_manifest(str(f)).items[0]
    doc = TextFileLoader().load(str(f))[0]
    assert item.item_id == doc.id


def test_directory_manifest_recurses_and_sorts(tmp_path: Path):
    (tmp_path / "sub").mkdir()
    (tmp_path / "b.txt").write_text("b", encoding="utf-8")
    (tmp_path / "a.txt").write_text("a", encoding="utf-8")
    (tmp_path / "sub" / "c.txt").write_text("c", encoding="utf-8")
    m = build_manifest(str(tmp_path))
    assert len(m) == 3
    # Deterministic order.
    assert m.items == sorted(m.items, key=lambda i: i.source)


def test_directory_manifest_filters_by_suffix(tmp_path: Path):
    (tmp_path / "keep.pdf").write_text("x", encoding="utf-8")
    (tmp_path / "skip.png").write_text("x", encoding="utf-8")
    (tmp_path / "keep.txt").write_text("x", encoding="utf-8")
    m = build_manifest(str(tmp_path), suffixes=[".pdf", ".txt"])
    sources = {Path(i.source).name for i in m.items}
    assert sources == {"keep.pdf", "keep.txt"}


def test_directory_manifest_enqueues_the_default_suffixes_including_xml(tmp_path: Path):
    """A directory ingest enqueues exactly ``DEFAULT_INGEST_SUFFIXES`` — since
    #828 PR 5a that includes JATS ``.xml``; an unknown suffix stays out."""
    from ragstack.ingestion.loaders import DEFAULT_INGEST_SUFFIXES

    for name in ("a.xml", "b.pdf", "c.txt", "d.md", "e.jsonl", "f.rst", "LICENSE"):
        (tmp_path / name).write_text("x", encoding="utf-8")
    m = build_manifest(str(tmp_path), suffixes=DEFAULT_INGEST_SUFFIXES)
    assert sorted(Path(i.source).name for i in m.items) == [
        "a.xml", "b.pdf", "c.txt", "d.md", "e.jsonl"]


def test_single_file_is_never_suffix_filtered(tmp_path: Path):
    """A by-reference single file reaches the loader whatever its suffix — the
    registry, not the manifest, refuses an unknown one (NoLoader, #833 item 1)."""
    from ragstack.ingestion.loaders import DEFAULT_INGEST_SUFFIXES

    f = tmp_path / "notes.rst"
    f.write_text("x", encoding="utf-8")
    assert len(build_manifest(str(f), suffixes=DEFAULT_INGEST_SUFFIXES)) == 1


def test_build_manifest_confines_to_ingest_root(tmp_path: Path):
    root = tmp_path / "corpus"
    root.mkdir()
    (root / "ok.txt").write_text("x", encoding="utf-8")
    outside = tmp_path / "secret.txt"
    outside.write_text("x", encoding="utf-8")

    assert len(build_manifest(str(root / "ok.txt"), ingest_root=str(root))) == 1
    with pytest.raises(LoaderError):
        build_manifest(str(outside), ingest_root=str(root))


def test_directory_manifest_drops_symlink_escaping_root(tmp_path: Path):
    """rglob follows symlinks, so a link inside the root pointing outside must be
    dropped from the manifest — not enumerated with an out-of-root item_id."""
    root = tmp_path / "corpus"
    root.mkdir()
    (root / "ok.txt").write_text("inside", encoding="utf-8")
    outside = tmp_path / "secret.txt"
    outside.write_text("outside", encoding="utf-8")
    link = root / "escape.txt"
    try:
        link.symlink_to(outside)
    except (OSError, NotImplementedError):
        pytest.skip("symlinks not supported on this platform")

    m = build_manifest(str(root), ingest_root=str(root))
    names = {Path(i.source).name for i in m.items}
    assert names == {"ok.txt"}  # the escaping symlink is gone


# --------------------------------------------------------------------------- #
# The upload staging tree is never part of a by-reference manifest
# (GHSA-62h2-c8fv-hj87)
# --------------------------------------------------------------------------- #


def _root_with_staging(tmp_path: Path) -> tuple[Path, Path]:
    """An ingest root holding one corpus file and one staged upload."""
    root = tmp_path / "root"
    (root / "corpus").mkdir(parents=True)
    (root / "corpus" / "paper.txt").write_text("corpus", encoding="utf-8")
    job_dir = root / "uploads" / "tenant" / "job-1"
    job_dir.mkdir(parents=True)
    (job_dir / "staged.txt").write_text("staged", encoding="utf-8")
    return root, job_dir


def test_a_walk_of_the_root_skips_the_staging_tree(tmp_path: Path, caplog):
    root, _job_dir = _root_with_staging(tmp_path)
    with caplog.at_level("INFO", logger="ragstack.ingestion.manifest"):
        m = build_manifest(str(root), ingest_root=str(root))
    assert [Path(i.source).name for i in m.items] == ["paper.txt"]
    # one line for the tree, and it names no staged file
    (line,) = [r.getMessage() for r in caplog.records if "staging" in r.getMessage()]
    assert "1 file(s)" in line and "staged.txt" not in line


@pytest.mark.parametrize("named", ["uploads", "uploads/tenant", "uploads/tenant/job-1",
                                   "uploads/tenant/job-1/staged.txt",
                                   "corpus/../uploads/tenant/job-1"])
def test_a_source_inside_the_staging_tree_is_refused(tmp_path: Path, named: str):
    root, _job_dir = _root_with_staging(tmp_path)
    with pytest.raises(UploadStagingError):
        build_manifest(str(root / named), ingest_root=str(root))


def test_a_link_into_the_staging_tree_is_refused_and_skipped(tmp_path: Path):
    root, job_dir = _root_with_staging(tmp_path)
    (root / "corpus" / "dir-link").symlink_to(job_dir, target_is_directory=True)
    (root / "corpus" / "file-link.txt").symlink_to(job_dir / "staged.txt")
    for link in ("dir-link", "file-link.txt"):
        with pytest.raises(UploadStagingError):
            build_manifest(str(root / "corpus" / link), ingest_root=str(root))
    m = build_manifest(str(root / "corpus"), ingest_root=str(root))
    assert [Path(i.source).name for i in m.items] == ["paper.txt"]


def test_a_linked_staging_root_is_still_the_staging_tree(tmp_path: Path):
    """``{root}/uploads`` may itself be a link (staging on another volume
    under the root): files are matched against where it resolves to."""
    root = tmp_path / "root"
    real = root / "volumes" / "staging" / "tenant" / "job-1"
    real.mkdir(parents=True)
    (real / "staged.txt").write_text("staged", encoding="utf-8")
    (root / "uploads").symlink_to(root / "volumes" / "staging", target_is_directory=True)
    (root / "paper.txt").write_text("corpus", encoding="utf-8")
    m = build_manifest(str(root), ingest_root=str(root))
    assert [Path(i.source).name for i in m.items] == ["paper.txt"]
    with pytest.raises(UploadStagingError):
        build_manifest(str(real / "staged.txt"), ingest_root=str(root))


def test_the_upload_job_enumerates_its_own_staging_dir(tmp_path: Path):
    """``staged=True`` is the upload job's own manifest: still confined to the
    root, and not filtered."""
    root, job_dir = _root_with_staging(tmp_path)
    m = build_manifest(str(job_dir), ingest_root=str(root), staged=True)
    assert [Path(i.source).name for i in m.items] == ["staged.txt"]
    with pytest.raises(LoaderError):
        build_manifest(str(tmp_path), ingest_root=str(root), staged=True)


def test_a_directory_merely_named_like_the_staging_tree_is_not_it(tmp_path: Path):
    root, _job_dir = _root_with_staging(tmp_path)
    for name in ("uploads-2024", "corpus/uploads"):
        (root / name).mkdir(parents=True)
        (root / name / "doc.txt").write_text("x", encoding="utf-8")
    m = build_manifest(str(root), ingest_root=str(root))
    assert sorted(str(Path(i.source).relative_to(root)) for i in m.items) == [
        "corpus/paper.txt", "corpus/uploads/doc.txt", "uploads-2024/doc.txt"]


def test_without_a_root_there_is_no_staging_tree(tmp_path: Path):
    root, job_dir = _root_with_staging(tmp_path)
    assert len(build_manifest(str(job_dir))) == 1
    assert confine_path_source(str(job_dir), None) == job_dir.resolve()
