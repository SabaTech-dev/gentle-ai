package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gentleman-programming/gentle-ai/v5/internal/model"
	"github.com/gentleman-programming/gentle-ai/v5/internal/reviewtransaction"
)

// opencodeRefuterCaptureFixture builds an OpenCode reviewing lineage whose
// captured lens carries a CRITICAL inferential finding, so the transaction-wide
// refuter batch is required, and returns the exact STATUS-issued binding.
func opencodeRefuterCaptureFixture(t *testing.T) (string, reviewtransaction.CompactStore, reviewtransaction.CompactRecord, []string, []byte) {
	t.Helper()
	openCodeV2RuntimeForTest(t)
	repo, lineage := frozenRuntimeReview(t, model.AgentOpenCode, true)
	store, err := reviewtransaction.CompactAuthoritativeStore(t.Context(), repo, lineage)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	transition, _ := frozenRuntimeStatusTransition(t, repo, lineage)
	if transition.ReasonCode != "provider_refuter_required" || transition.Collect == nil || len(transition.Collect.Inputs) != 1 {
		t.Fatalf("refuter transition = %#v", transition)
	}
	binding := []string{"--cwd", repo}
	for _, argument := range transition.Collect.Inputs[0].Arguments {
		if argument.Name == "role" || argument.Name == "agent" {
			continue
		}
		binding = append(binding, "--"+argument.Name, argument.Value)
	}
	request, err := reviewProviderNewRefuterRequest(t.Context(), repo, store.Dir, record.State, record.State.CapturePhaseRevision)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(facadeRefuterResult{
		RequestHash: request.RequestHash,
		Results: []facadeRefuterOutcome{{
			FindingID: "R3-001", Outcome: reviewtransaction.OutcomeCorroborated,
			ProofRefs: []string{"tracked.txt:1 independent reproduction"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return repo, store, record, binding, raw
}

func TestOpenCodeCaptureRefuterInputAdvancesAuthority(t *testing.T) {
	repo, store, record, binding, raw := opencodeRefuterCaptureFixture(t)
	input := writeReviewCLIRawInput(t, raw)
	var output bytes.Buffer
	args := append(append([]string{"capture-refuter"}, binding...), "--agent", string(model.AgentOpenCode), "--input", input)
	if err := RunReview(args, &output); err != nil {
		t.Fatalf("capture-refuter --agent opencode --input: %v\n%s", err, output.String())
	}
	updated, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if updated.State.State != reviewtransaction.StateCorrectionRequired {
		t.Fatalf("state after refuter capture = %q, want correction_required", updated.State.State)
	}
	request, err := reviewProviderNewRefuterRequest(t.Context(), repo, store.Dir, record.State, record.State.CapturePhaseRevision)
	if err != nil {
		t.Fatal(err)
	}
	if _, found := updated.State.AdmittedRoleResult(reviewtransaction.CompactRoleRefuter, record.State.CapturePhaseRevision, record.State.InitialSnapshot.Identity, request.RequestHash); !found {
		t.Fatal("admitted refuter result is missing from compact authority")
	}
	transition, _ := frozenRuntimeStatusTransition(t, repo, record.State.LineageID)
	if transition.ReasonCode == "provider_refuter_required" {
		t.Fatal("lineage still stuck in provider_refuter_required")
	}
}

func TestOpenCodeCaptureRefuterInputRefusalsLeaveAuthorityUnchanged(t *testing.T) {
	repo, store, record, binding, raw := opencodeRefuterCaptureFixture(t)
	request, err := reviewProviderNewRefuterRequest(t.Context(), repo, store.Dir, record.State, record.State.CapturePhaseRevision)
	if err != nil {
		t.Fatal(err)
	}
	badHash := "sha256:" + strings.Repeat("9", 64)
	badBinding := func(name, value string) []string {
		copied := append([]string(nil), binding...)
		for index := range copied {
			if copied[index] == "--"+name {
				copied[index+1] = value
				break
			}
		}
		return copied
	}
	for _, test := range []struct {
		name  string
		bargs []string
		raw   []byte
		want  string
	}{
		{
			name:  "wrong lineage",
			bargs: badBinding("lineage", "review-deadbeef"),
			want:  "invalid rctx3 repository context",
		},
		{
			name:  "wrong target",
			bargs: badBinding("target", "sha256:"+strings.Repeat("1", 64)),
			want:  "invalid rctx3 repository context",
		},
		{
			name:  "wrong expected revision",
			bargs: badBinding("expected-revision", "sha256:"+strings.Repeat("2", 64)),
			want:  "invalid rctx3 repository context",
		},
		{
			name:  "wrong repository context",
			bargs: badBinding("repository-context", "rctx2_"+strings.Repeat("a", 64)),
			want:  "repository context",
		},
		{
			name: "wrong request hash",
			raw: mustJSONRefuter(t, facadeRefuterResult{
				RequestHash: badHash,
				Results: []facadeRefuterOutcome{{
					FindingID: "R3-001", Outcome: reviewtransaction.OutcomeCorroborated,
					ProofRefs: []string{"tracked.txt:1 independent reproduction"},
				}},
			}),
			want: "does not bind the requested batch",
		},
		{
			name: "unknown finding id",
			raw: mustJSONRefuter(t, facadeRefuterResult{
				RequestHash: request.RequestHash,
				Results: []facadeRefuterOutcome{{
					FindingID: "R3-999", Outcome: reviewtransaction.OutcomeCorroborated,
					ProofRefs: []string{"tracked.txt:1 independent reproduction"},
				}},
			}),
			want: "unexpected finding",
		},
		{
			name: "unsupported outcome",
			raw: mustJSONRefuter(t, facadeRefuterResult{
				RequestHash: request.RequestHash,
				Results: []facadeRefuterOutcome{{
					FindingID: "R3-001", Outcome: "unknown",
					ProofRefs: []string{"tracked.txt:1 independent reproduction"},
				}},
			}),
			want: "unsupported outcome",
		},
		{
			name: "missing proof refs",
			raw: mustJSONRefuter(t, facadeRefuterResult{
				RequestHash: request.RequestHash,
				Results: []facadeRefuterOutcome{{
					FindingID: "R3-001", Outcome: reviewtransaction.OutcomeCorroborated,
				}},
			}),
			want: "proof_refs",
		},
		{name: "malformed json", raw: []byte(`{"refuter_request_hash":`), want: "refuter provider result admission incomplete"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bargs := test.bargs
			if bargs == nil {
				bargs = binding
			}
			data := test.raw
			if data == nil {
				data = raw
			}
			input := writeReviewCLIRawInput(t, data)
			args := append(append([]string{"capture-refuter"}, bargs...), "--agent", string(model.AgentOpenCode), "--input", input)
			err := RunReview(args, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("capture-refuter refusal = %v, want %q", err, test.want)
			}
			after, loadErr := store.Load()
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if after.State.CapturePhaseRevision != record.State.CapturePhaseRevision || after.State.State != reviewtransaction.StateReviewing {
				t.Fatalf("refused capture mutated authority: state=%q revision=%q", after.State.State, after.State.CapturePhaseRevision)
			}
			if _, found := after.State.AdmittedRoleResult(reviewtransaction.CompactRoleRefuter, record.State.CapturePhaseRevision, record.State.InitialSnapshot.Identity, request.RequestHash); found {
				t.Fatal("refused capture persisted a refuter result")
			}
		})
	}
}

func TestOpenCodeCaptureRefuterRejectsSpawnModes(t *testing.T) {
	_, store, record, binding, raw := opencodeRefuterCaptureFixture(t)
	input := writeReviewCLIRawInput(t, raw)
	for _, test := range []struct {
		name, want string
		tail       []string
	}{
		{name: "execute", tail: []string{"--execute=true"}, want: "cannot be combined with --input"},
		{name: "materialize", tail: []string{"--materialize=true"}, want: "cannot be combined with --input"},
		{name: "missing input", want: "requires --lineage"},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := append([]string{"capture-refuter"}, binding...)
			args = append(args, "--agent", string(model.AgentOpenCode))
			if test.name != "missing input" {
				args = append(args, "--input", input)
			}
			args = append(args, test.tail...)
			err := RunReview(args, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("capture-refuter %s refusal = %v, want %q", test.name, err, test.want)
			}
			after, loadErr := store.Load()
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if after.State.CapturePhaseRevision != record.State.CapturePhaseRevision || after.State.State != reviewtransaction.StateReviewing {
				t.Fatalf("refused mode mutated authority: state=%q revision=%q", after.State.State, after.State.CapturePhaseRevision)
			}
		})
	}
}

func mustJSONRefuter(t *testing.T, result facadeRefuterResult) []byte {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
