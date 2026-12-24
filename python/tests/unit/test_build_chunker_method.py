"""_build_chunker must honour every canonical chunk method.

Regression: the validation list was a hand-copied literal missing `fixed_token`
and `semantic_pooled`, so those silently fell back to char-based `fixed` before
the method-specific handling could run — a token-window request became char
chunking. We spy on `make_chunker` to isolate the guard from the tokenizer/embed
machinery each method otherwise pulls in."""
import pytest

from ragstack.api import deps
from ragstack.ingestion import chunker_config
from ragstack.ingestion.chunkers import CHUNK_METHODS


def _spy_method(monkeypatch, method):
    seen = {}

    def fake_make_chunker(m, **kw):
        seen["method"] = m
        return object()

    monkeypatch.setattr(deps.settings, "chunk_method", method)
    # As if CHUNK_METHOD were set: _build_chunker serves the settings-derived
    # collection, which follows chunk_method only when it is CONFIGURED — the
    # unconfigured default (fixed_token since 2026-10-06) is for new collections
    # and leaves it on `fixed` (Settings.unrecorded_chunk_method).
    # A pydantic private attribute lives in __pydantic_private__, not the instance
    # __dict__: pytest >= 9.2 setattr() would record it as absent and its undo
    # would DELETE it from the shared settings object, so patch the dict entry.
    monkeypatch.setitem(deps.settings.__pydantic_private__, "_chunk_method_configured", True)
    monkeypatch.setattr(deps.settings, "embedding_model", "some/model")
    # The API builds through the shared factory (#647); intercept it there.
    monkeypatch.setattr(chunker_config, "make_chunker", fake_make_chunker)
    # semantic_pooled/semantic build a real embed bridge; neutralise it.
    monkeypatch.setattr(deps, "SyncEmbedBridge", lambda *_a, **_k: object())
    # every method builds a token counter; neutralise that too.
    monkeypatch.setattr(chunker_config, "make_token_counter", lambda *_a, **_k: object())
    # An explicit window: the build is eager, so make_chunker is reached at once.
    monkeypatch.setattr(deps.settings, "chunk_max_tokens", 1024)
    deps._build_chunker()
    return seen.get("method")


@pytest.mark.parametrize("method", ["fixed_token", "semantic_pooled"])
def test_canonical_methods_reach_make_chunker_unchanged(monkeypatch, method):
    assert _spy_method(monkeypatch, method) == method  # not silently "fixed"


def test_unknown_method_falls_back_to_fixed(monkeypatch):
    assert _spy_method(monkeypatch, "not-a-method") == "fixed"


def test_guard_uses_canonical_set():
    assert "fixed_token" in CHUNK_METHODS and "semantic_pooled" in CHUNK_METHODS
