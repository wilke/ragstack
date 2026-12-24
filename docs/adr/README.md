# Architecture Decision Records

Each ADR captures **one** significant architectural decision: the context that forced
it, the options weighed, the decision, and the consequences accepted. ADRs are
immutable once accepted — to change a decision, add a new ADR that *supersedes* the
old one, leaving an audit trail of how the system's thinking evolved.

Format follows [Michael Nygard's ADR pattern](https://cognitect.com/blog/2011/11/15/documenting-architecture-decisions).

## Index

| # | Title | Status |
|---|---|---|
| [0001](0001-execution-topology.md) | Execution topology: workflow engine, Go, and Python ownership | Superseded by 0006 |
| [0002](0002-collection-identity.md) | Collection identity: content-addressed stores + a durable registry | Accepted |
| [0003](0003-access-control.md) | Access control: physical tenancy, collection-level ownership, two roles | Accepted |
| [0004](0004-users-groups-shares.md) | Users, groups, and shares: Postgres ACLs with grant-option delegation | Accepted |
| [0005](0005-tenant-anatomy.md) | Anatomy of a tenant: dedicated stateful stores, scripted provisioning | Accepted |
| [0006](0006-execution-topology-revised.md) | Execution topology, revised from the production build: one ingest plane, Python online plane, Go by measured trigger | Proposed; superseded in part by 0016 |
| [0007](0007-tenant-control-plane.md) | Tenant control plane: `ragstack-ctl` owns tenant lifecycle, credentials, gateway and supervision | Proposed |
| [0008](0008-prompt-templates.md) | Generation is configurable, not arbitrary: named server-side prompt templates | Proposed |
| [0009](0009-registry-selection-for-bulk-workers.md) | Which collection registry a bulk worker resolves against: a NAME on the submission, the DSN in the worker's secret file | Proposed |
| [0010](0010-tool-image-binding.md) | Three artifacts, each a build of a tag — tools image, server, workflow (GoWe id = text + image name); release order is linear; identity in labels + receipt; no image override |  Accepted |
| [0011](0011-provenance-records.md) | Provenance records: one record format (`ragstack.provenance/1`, fingerprinted core), one ambient API, written into the artifact it describes; Workflow Run RO-Crate for interchange | Accepted |
| [0012](0012-document-chunk-registry.md) | A document and chunk registry is the system of record; the stores are projections of it | Proposed |
| [0013](0013-collection-owns-its-data.md) | A collection owns its data: each collection instance has its own stores; existing collections move after a risk check | Proposed |
| [0014](0014-backups-and-eviction.md) | Collection backups belong to the owner; eviction needs a current backup, deletion does not | Proposed |
| [0015](0015-loads-build-new-stores.md) | Loads build new stores, then switch: one leased load at a time, fenced writes, drop only what nothing can reach | Proposed |
| [0016](0016-go-serving-plane.md) | The tenant API moves to Go; Python stays as workflow steps | Accepted |

## Conventions

- **Filename:** `NNNN-kebab-title.md`, zero-padded, monotonic.
- **Status:** `Proposed` → `Accepted` → (`Deprecated` \| `Superseded by NNNN`).
- **Keep it short** — one screen. Link out to deep docs (`../ARCHITECTURE-DEEP-DIVE.md`) rather than restating them.
- **Never edit an accepted ADR's decision** — supersede it with a new record.
