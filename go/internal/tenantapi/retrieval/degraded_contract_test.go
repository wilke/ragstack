package retrieval

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
	"github.com/ragstack/ragstack/internal/tenantapi/wire/schematest"
)

// Step P21: a failed leg is named with exactly the contract's values. Every
// error a leg can be answered around (degradable) must give an entry that
// contracts/schemas/degraded_entry.json accepts, with a reason out of
// wire.PartialLegReasons; anything else would be a contract break the moment
// an operator sets QUERY_PARTIAL_LEGS=true.
func TestPartialEntriesUseTheContractValues(t *testing.T) {
	if ComponentVector != wire.ComponentVector || ComponentText != wire.ComponentText {
		t.Fatal("retrieval's components must be wire's")
	}
	loader := schematest.NewLoader("../../../../contracts/schemas")
	errs := []error{
		context.DeadlineExceeded,
		&vector.Error{Kind: vector.KindTimeout, Op: "search"},
		&vector.Error{Kind: vector.KindUnreachable, Op: "search"},
		&vector.Error{Kind: vector.KindUpstream, Op: "search"},
		&vector.Error{Kind: vector.KindProtocol, Op: "search"},
		&vector.Error{Kind: vector.KindReplyTooLarge, Op: "search"},
		&text.Error{Kind: text.KindTimeout, Op: "search"},
		&text.Error{Kind: text.KindUnreachable, Op: "search"},
		&text.Error{Kind: text.KindStore, Op: "search"},
		&embed.Error{Kind: embed.KindStatus, Status: 503},
		&embed.Error{Kind: embed.KindTransport},
		&embed.Error{Kind: embed.KindTimeout},
		&embed.Error{Kind: embed.KindAllFailed},
		errors.New("anything else"),
	}
	for _, leg := range []string{LegVector, LegText} {
		for _, err := range errs {
			entries := partialEntries([]legFailure{{leg, err}, {leg, err}})
			if len(entries) != 1 {
				t.Fatalf("%s/%v: one entry per component, got %v", leg, err, entries)
			}
			e := entries[0]
			if e.Component != leg || !slices.Contains(wire.PartialLegReasons, e.Reason) {
				t.Errorf("%s/%v: entry %+v is outside the contract", leg, err, e)
			}
			b, _ := json.Marshal(e)
			if verr := loader.Validate("degraded_entry.json", b); verr != nil {
				t.Errorf("%s/%v: %v", leg, err, verr)
			}
		}
	}
	both := partialEntries([]legFailure{{LegText, errs[6]}, {LegVector, errs[1]}, {LegText, errs[7]}})
	want := []wire.DegradedEntry{{Component: "text", Reason: "timeout"}, {Component: "vector", Reason: "timeout"}}
	if !slices.Equal(both, want) {
		t.Fatalf("got %v, want %v", both, want)
	}
}
