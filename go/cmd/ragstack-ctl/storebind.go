package main

// `ragstack-ctl tenant set-store-bind` (GHSA-w4w3-v9g6-hx87): record where a
// tenant's own qdrant and elasticsearch listen. The plan is in
// internal/ctl/ops/storebind.go; this file translates the command line.

import (
	"flag"
	"fmt"

	"github.com/ragstack/ragstack/internal/ctl/ops"
	"github.com/ragstack/ragstack/internal/ctl/registry"
)

func setStoreBindUsage() int {
	fmt.Fprintf(stderr, `usage: ragstack-ctl tenant set-store-bind <name> loopback|all %s

Where this tenant's OWN qdrant and elasticsearch listen. It writes the
registry's stores.bind (and restart_pending) and nothing else; every launch
description reads that field — the units, the instance supervisor,
`+"`render up-sh`"+` and ops/coconut/restore.sh.

  loopback  the default (an absent stores.bind): qdrant HTTP and gRPC on
            127.0.0.1, elasticsearch HTTP and transport on _local_
            (127.0.0.1 and ::1)
  all       every interface (0.0.0.0)

Effective at each store's NEXT start; running stores keep their address and
this command does not restart them:
  ragstack-ctl tenant restart <name> --only qdrant,es
`+"`ragstack-ctl doctor <name>`"+` reports store_listens_non_loopback for a
store whose listener is still on a non-loopback address.

Shared stores are not this tenant's and are not affected. A local postgres
binds 127.0.0.1 either way. CLI-only: --direct is implied and --server is
refused. A row carrying stores.bind can only be read by a ctl binary that
knows the field.
`, opFlagSummary)
	return exitUsage
}

// cmdTenantSetStoreBind is `ragstack-ctl tenant set-store-bind <name> <bind>`.
func cmdTenantSetStoreBind(args []string, registryPath, ragRoot string, jsonOut bool) int {
	fs := flag.NewFlagSet("tenant set-store-bind", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o := addOpFlags(fs, registryPath, ragRoot, jsonOut)

	pos, rest := takePositionals(args, 2)
	if err := fs.Parse(rest); err != nil {
		return exitUsage
	}
	pos = append(pos, fs.Args()...)
	if len(pos) != 2 {
		return setStoreBindUsage()
	}
	name, bind := pos[0], pos[1]
	if bind != registry.StoreBindLoopback && bind != registry.StoreBindAll {
		return usageErr("set-store-bind: %q is not loopback or all (the registry records the choice, not an "+
			"address: loopback renders 127.0.0.1 / _local_, all renders 0.0.0.0)", bind)
	}
	if code := refuseServerFlag(fs, "tenant set-store-bind", "it decides what a tenant's stores are reachable "+
		"from, a trusted-operator choice made on the host; the daemon has no route for the verb"); code != exitOK {
		return code
	}
	*o.direct = true
	rc := submitOp(o, tenantOpTarget(name, "set-store-bind"), map[string]any{"bind": bind})
	if rc == exitOK && !*o.dryRun && bind == registry.StoreBindAll {
		fmt.Fprintln(stderr, ops.StoreBindWarning)
	}
	return rc
}
