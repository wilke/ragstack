package settings

import (
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	cases := map[string]Class{
		// secrets: explicit
		"API_KEYS": Secret, "API_KEY_TENANTS": Secret, "API_KEY_ROLES": Secret,
		// the digest form of the key ledger (go-api-phase1 5.4, stage B)
		"API_KEY_DIGESTS": Secret, "API_KEY_DIGEST_TENANTS": Secret, "API_KEY_DIGEST_ROLES": Secret,
		// secrets: pattern
		"QDRANT_API_KEY": Secret, "ELASTICSEARCH_API_KEY": Secret, "OPENAI_API_KEY": Secret,
		"POSTGRES_DSN": Secret, "USER_STORE_DSN": Secret, "COLLECTION_STORE_DSN": Secret,
		"NEO4J_PASSWORD": Secret, "NEO4J_AUTH": Secret, "GOWE_TOKEN": Secret,
		"TENANT_PG_PASSWORD": Secret, "TENANT_API_KEY_USER": Secret, "TENANT_API_KEY_ADMIN": Secret,
		"SOME_SECRET": Secret, "X_TOKEN_Y": Secret, "FOO_KEY": Secret,
		// The postgres password's SECOND name: secrets.env carries it so the
		// unit can hand the value to apptainer through the environment instead
		// of an argv, and it has to redact exactly like the first.
		"APPTAINERENV_POSTGRES_PASSWORD": Secret,
		// executable surface
		"PYTHONPATH": ExecutableSurface, "PATH": ExecutableSurface, "HF_HOME": ExecutableSurface,
		"INGEST_ROOT": ExecutableSurface, "COLLECTION_MANIFEST_DIR": ExecutableSurface,
		"USER_STORE_PATH": ExecutableSurface, "JOB_STORE_PATH": ExecutableSurface, "COLLECTION_STORE_PATH": ExecutableSurface,
		"COLLECTIONS_FILE": ExecutableSurface, "MODELS_REGISTRY_FILE": ExecutableSurface, "GOWE_WORKFLOW_CWL": ExecutableSurface,
		// The image store dirs the boot identity check reads (ADR-0010 decision
		// 7, #655 step 4): a host path, the CWL paths' sibling — CLI-only.
		"GOWE_IMAGE_DIRS": ExecutableSurface,
		// A path the API loads and validates at startup, whose records become
		// the prompts the tenant answers with (ADR-0008): executable surface,
		// so `env set` may write it and an HTTP caller may not.
		"PROMPT_TEMPLATES_FILE": ExecutableSurface,
		// The per-tenant tool image override is RETIRED (ADR-0010 decision 5,
		// #655): the API refuses to boot with it set, so the ctl must never
		// write it — Unsupported, with a reason (TestRetired).
		"GOWE_TOOL_IMAGE": Unsupported,
		"QDRANT_URL":      ExecutableSurface, "ELASTICSEARCH_URL": ExecutableSurface, "NEO4J_URI": ExecutableSurface,
		"EMBEDDING_ENDPOINTS": ExecutableSurface, "EMBEDDING_SIDECAR_URL": ExecutableSurface, "CROSSENCODER_SIDECAR_URL": ExecutableSurface,
		"LLM_ENDPOINT": ExecutableSurface, "GOWE_URL": ExecutableSurface, "WORKSPACE_URL": ExecutableSurface,
		// #847 G2b: where the workers connect for the glossary model, and WHICH
		// worker variable is sent as its bearer — both CLI-only.
		"SYMBOL_GLOSSARY_LLM_ENDPOINT": ExecutableSurface, "SYMBOL_GLOSSARY_LLM_API_KEY_ENV": ExecutableSurface,
		"SYMBOL_GLOSSARY_LLM_MODEL": Public, "SYMBOL_GLOSSARY_LLM_INPUTS_JSON": Public,
		"MODEL_URL_ALLOWLIST": ExecutableSurface, "PORT": ExecutableSurface, "ROOT_PATH": ExecutableSurface,
		// public (config.py Settings fields)
		"DEFAULT_ROLE": Public, "IDENTITY_PROVIDER": Public, "ADMIN_SUBJECTS": Public, "MAX_COLLECTIONS": Public,
		"USER_STORE_BACKEND": Public, "ACL_BACKFILL_OWNER": Public, "VECTOR_BACKEND": Public, "TEXT_BACKEND": Public,
		"GRAPH_BACKEND": Public, "JOB_STORE_BACKEND": Public, "COLLECTION_STORE_BACKEND": Public, "EMBEDDING_API": Public,
		"EMBEDDING_MODEL": Public, "EMBEDDING_MODEL_DIM": Public, "RERANK_ENABLED": Public, "LLM_MODEL": Public,
		"REQUIRE_DURABLE_BACKENDS": Public, "MAX_DOCUMENT_BYTES": Public, "LOG_LEVEL": Public, "INGEST_BACKEND": Public,
		"GOWE_WORKER_GROUP": Public, "NEO4J_USER": Public, "MAX_COLLECTIONS_PER_OWNER": Public, "MAX_CHUNKS_PER_COLLECTION": Public,
		// A comma-separated list of chunk-method names (#609, #615) — no
		// credential, and the one setting an operator has to change at a worker
		// image roll, so it must stay editable through the typed env API rather
		// than fall through to Unsupported (where `env set` would refuse it and
		// adopt would record it as drift).
		"INGEST_WORKER_UNSUPPORTED_METHODS": Public,
		"ALLOW_USER_COLLECTION_CREATE":      Public, "RATE_LIMIT_COLLECTIONS_CREATE_PER_HOUR": Public, "RATE_LIMIT_INGEST_PER_HOUR": Public,
		"QDRANT_COLLECTION_EXPLICIT": Public, "ELASTICSEARCH_INDEX": Public, "QDRANT_TIMEOUT": Public, "ELASTICSEARCH_TIMEOUT": Public,
		"DEFAULT_COLLECTION_ID": Public, "CHUNK_METHOD": Public, "CHUNK_SIZE": Public, "CHUNK_OVERLAP": Public,
		"DOI_ENRICHMENT_ENABLED": Public, "DOI_ENRICHMENT_MAILTO": Public, "RETRIEVAL_DEMOTE_BOILERPLATE": Public,
		"RETRIEVAL_MAX_PER_DOC": Public, "IDENTITY_KEY_CACHE_TTL_SECONDS": Public, "QDRANT_VECTOR_DATATYPE": Public, "QDRANT_SEARCH_HNSW_EF": Public,
		"QDRANT_SEARCH_QUANTIZATION_RESCORE": Public, "QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": Public,
		// The two per-collection routing tables are one class, together, and it is
		// the CLI-only class: a JSON map of physical-store-name -> instance URL
		// decides where the process connects, like QDRANT_URL / ELASTICSEARCH_URL.
		"QDRANT_COLLECTION_ROUTES": ExecutableSurface, "ES_COLLECTION_ROUTES": ExecutableSurface,
		// public despite the pattern (reviewed exceptions)
		"CHUNK_MAX_TOKENS": Public, "CHUNK_TOKEN_COUNTER": Public, "EMBEDDING_MAX_BATCH_TOKENS": Public,
		"EMBEDDING_CHARS_PER_TOKEN": Public, "GOWE_RECEIPTS_OUTPUT_KEY": Public, "GOWE_SHARDS_INPUT_KEY": Public,
		// unknown
		"TENANT_ES_HEAP": Unsupported, "TENANT_STORE_KIND": Unsupported, "FOO": Unsupported, "": Unsupported,
		"lowercase": Unsupported,
	}
	for k, want := range cases {
		if got := Classify(k); got != want {
			t.Errorf("Classify(%q) = %s, want %s", k, got, want)
		}
	}
}

func TestRetired(t *testing.T) {
	reason, ok := Retired("GOWE_TOOL_IMAGE")
	if !ok || !strings.Contains(reason, "ADR-0010") || !strings.Contains(reason, "#655") {
		t.Errorf("Retired(GOWE_TOOL_IMAGE) = %q, %v; want a reason naming ADR-0010 and #655", reason, ok)
	}
	if Classify("GOWE_TOOL_IMAGE") != Unsupported {
		t.Errorf("a retired key must classify Unsupported so no surface writes it")
	}
	for k := range retired {
		if public[k] || executableSurface[k] || secretExplicit[k] {
			t.Errorf("%q is retired and also in a live table", k)
		}
	}
	if _, ok := Retired("LOG_LEVEL"); ok {
		t.Errorf("LOG_LEVEL is not retired")
	}
}

func TestTablesAreDisjointAndUpper(t *testing.T) {
	for _, k := range PublicKeys() {
		if k != strings.ToUpper(k) {
			t.Errorf("public key %q not upper-case", k)
		}
		if executableSurface[k] {
			t.Errorf("%q in both public and executable-surface tables", k)
		}
		if Classify(k) != Public {
			t.Errorf("public table entry %q classifies as %s", k, Classify(k))
		}
	}
	for _, k := range ExecutableSurfaceKeys() {
		if Classify(k) != ExecutableSurface {
			t.Errorf("executable-surface entry %q classifies as %s", k, Classify(k))
		}
	}
	for k := range publicDespitePattern {
		if !secretPattern.MatchString(k) {
			t.Errorf("%q is listed as an exception but does not match the secret pattern — drop it", k)
		}
		if !public[k] {
			t.Errorf("%q is an exception but not in the public table", k)
		}
	}
}

func TestRedact(t *testing.T) {
	if got := Redact("API_KEYS", `["abc"]`); got != Redacted {
		t.Errorf("Redact secret = %q", got)
	}
	if got := Redact("API_KEYS", ""); got != "" {
		t.Errorf("empty secret should stay empty, got %q", got)
	}
	if got := Redact("LOG_LEVEL", "INFO"); got != "INFO" {
		t.Errorf("Redact public = %q", got)
	}
}

const (
	canaryA = "9f1c4e8d2b7a6c5e4d3f2a1b0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a3b2c1d" // 64 hex
	canaryB = "legacy-key-value-01"
	canaryC = "revoked0123456789"
	short   = "abc"
)

func TestRedactorSeeds(t *testing.T) {
	r := NewRedactor(canaryA, canaryB, short)
	r.Add(canaryC, canaryB)
	if r.Seeds() != 3 {
		t.Fatalf("Seeds = %d, want 3 (short dropped, duplicate collapsed)", r.Seeds())
	}
	in := "cur=" + canaryA + " legacy=" + canaryB + " revoked=" + canaryC + " short=" + short +
		" twice=" + canaryA + canaryA + " json={\"" + canaryA + "\":\"dev\"}"
	out := r.Redact(in)
	for _, c := range []string{canaryA, canaryB, canaryC} {
		if strings.Contains(out, c) {
			t.Errorf("canary %q survived: %s", c, out)
		}
	}
	if !strings.Contains(out, "short="+short) {
		t.Errorf("short value must not be redacted: %s", out)
	}
	if !strings.Contains(out, "json={\""+Redacted+"\":\"dev\"}") {
		t.Errorf("json context lost: %s", out)
	}
}

func TestRedactorPatterns(t *testing.T) {
	r := NewRedactor()
	sig := strings.Repeat("ab", 64)
	in := strings.Join([]string{
		"un=user@patricbrc.org|tokenid=123|expiry=1|sig=" + sig,
		"API_KEYS='[\"" + canaryA + "\"]'",
		"  API_KEY_TENANTS='{\"" + canaryA + "\":\"dev\"}'",
		"+POSTGRES_DSN=postgresql://u:p@h:5/db",
		"# NEO4J_PASSWORD=hunter2hunter2",
		"-TENANT_API_KEY_USER=" + canaryA,
		"LOG_LEVEL=INFO",
		"QDRANT_URL=http://localhost:24041",
		"CHUNK_MAX_TOKENS=512",
		"GOWE_TOKEN=",
		"text with " + canaryA + " unseeded stays (pattern pass only)",
	}, "\n")
	out := r.Redact(in)
	lines := strings.Split(out, "\n")
	want := []string{
		"un=user@patricbrc.org|tokenid=123|expiry=1|sig=" + Redacted,
		"API_KEYS=" + Redacted,
		"  API_KEY_TENANTS=" + Redacted,
		"+POSTGRES_DSN=" + Redacted,
		"# NEO4J_PASSWORD=" + Redacted,
		"-TENANT_API_KEY_USER=" + Redacted,
		"LOG_LEVEL=INFO",
		"QDRANT_URL=http://localhost:24041",
		"CHUNK_MAX_TOKENS=512",
		"GOWE_TOKEN=",
		"text with " + canaryA + " unseeded stays (pattern pass only)",
	}
	for i := range want {
		if i >= len(lines) || lines[i] != want[i] {
			t.Errorf("line %d:\n got %q\nwant %q", i, lines[i], want[i])
		}
	}
	if strings.Contains(out, sig) || strings.Contains(out, "hunter2") || strings.Contains(out, "u:p@h") {
		t.Errorf("secret survived: %s", out)
	}
	// Idempotent.
	if r.Redact(out) != out {
		t.Errorf("not idempotent")
	}
	if RedactText("QDRANT_API_KEY=x") != "QDRANT_API_KEY="+Redacted {
		t.Errorf("RedactText")
	}
}

// The digest form of the key ledger is secret by NAME, not only by the
// pattern, and its values are redacted wherever a line assigns them.
func TestKeyDigestSettingsAreSecret(t *testing.T) {
	digest := "sha256:" + strings.Repeat("0123456789abcdef", 4)
	for _, key := range []string{"API_KEY_DIGESTS", "API_KEY_DIGEST_TENANTS", "API_KEY_DIGEST_ROLES"} {
		if !secretExplicit[key] || !IsSecret(key) || Classify(key) != Secret {
			t.Errorf("%s is not secret-class by name", key)
		}
		if got := Redact(key, `["`+digest+`"]`); got != Redacted {
			t.Errorf("Redact(%s) shows the value", key)
		}
		for _, line := range []string{
			key + `='["` + digest + `"]'`,
			"export " + key + `='{"` + digest + `":"dev"}'`,
			"+" + key + "=" + digest,
		} {
			if out := RedactText(line); strings.Contains(out, digest[:20]) || !strings.Contains(out, key+"="+Redacted) {
				t.Errorf("%s: an assignment keeps its value: %q", key, out)
			}
		}
	}
	// A seeded digest is struck out of free text; the key's fingerprint (the
	// digest's first 23 characters) is not, because the ledger and the logs
	// name keys by it.
	r := NewRedactor(digest)
	fp := digest[:len("sha256:")+16]
	out := r.Redact("revoked " + fp + "; entry " + digest)
	if strings.Contains(out, digest) || !strings.Contains(out, "revoked "+fp+";") {
		t.Errorf("redaction of a digest beside its fingerprint: %q", out)
	}
}
