package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gentleman-programming/gentle-ai/v5/internal/model"
	"github.com/gentleman-programming/gentle-ai/v5/internal/reviewtransaction"
)

// S1a: independent verifier probes for the host-relay refuter capture.

func verifierAuthorityDigest(t *testing.T, repo string) string {
	t.Helper()
	root := filepath.Join(repo, ".git", "gentle-ai")
	h := sha256.New()
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(raw)
		h.Write([]byte{0})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func verifierRefuterFixture(t *testing.T) (string, reviewtransaction.CompactStore, reviewtransaction.CompactRecord, []string, reviewProviderRefuterRequest) {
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
		t.Fatalf("transition = %#v, want one provider_refuter_required input", transition)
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
	return repo, store, record, binding, request
}

func verifierRefuterBinding(binding []string, name, value string) []string {
	copied := append([]string(nil), binding...)
	for index := range copied {
		if copied[index] == "--"+name {
			copied[index+1] = value
			break
		}
	}
	return copied
}

func verifierRefuterResults(request reviewProviderRefuterRequest, outcome string) []facadeRefuterOutcome {
	results := make([]facadeRefuterOutcome, 0, len(request.Claims))
	for _, claim := range request.Claims {
		results = append(results, facadeRefuterOutcome{
			FindingID: claim.FindingID, Outcome: reviewtransaction.EvidenceOutcome(outcome),
			ProofRefs: []string{"tracked.txt:1 independent reproduction"},
		})
	}
	return results
}

func verifierRefuterJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestVerifierRefuterInputRefusalsLeaveAuthorityByteIdentical(t *testing.T) {
	repo, store, record, binding, request := verifierRefuterFixture(t)
	claim0 := request.Claims[0].FindingID
	all := verifierRefuterResults(request, "corroborated")
	wrongHash := "sha256:" + strings.Repeat("9", 64)
	duplicate := append([]facadeRefuterOutcome{{FindingID: claim0, Outcome: reviewtransaction.OutcomeCorroborated, ProofRefs: []string{"tracked.txt:1 independent reproduction"}}}, all...)
	unknownFinding := append([]facadeRefuterOutcome{{FindingID: "R9-999", Outcome: reviewtransaction.OutcomeCorroborated, ProofRefs: []string{"tracked.txt:1 independent reproduction"}}}, all[1:]...)
	badOutcome := append([]facadeRefuterOutcome{{FindingID: claim0, Outcome: "maybe", ProofRefs: []string{"tracked.txt:1 independent reproduction"}}}, all[1:]...)
	missingProof := append([]facadeRefuterOutcome{{FindingID: claim0, Outcome: reviewtransaction.OutcomeCorroborated}}, all[1:]...)
	emptyProof := append([]facadeRefuterOutcome{{FindingID: claim0, Outcome: reviewtransaction.OutcomeCorroborated, ProofRefs: []string{}}}, all[1:]...)
	placeholderProof := append([]facadeRefuterOutcome{{FindingID: claim0, Outcome: reviewtransaction.OutcomeCorroborated, ProofRefs: []string{"none"}}}, all[1:]...)
	for _, test := range []struct {
		name  string
		bargs []string
		raw   []byte
	}{
		{name: "wrong lineage", bargs: verifierRefuterBinding(binding, "lineage", "review-0000000000000000")},
		{name: "wrong target", bargs: verifierRefuterBinding(binding, "target", "sha256:"+strings.Repeat("1", 64))},
		{name: "wrong expected revision", bargs: verifierRefuterBinding(binding, "expected-revision", "sha256:"+strings.Repeat("2", 64))},
		{name: "wrong repository context", bargs: verifierRefuterBinding(binding, "repository-context", "rctx2_"+strings.Repeat("a", 64))},
		{name: "wrong request hash", raw: verifierRefuterJSON(t, facadeRefuterResult{RequestHash: wrongHash, Results: all})},
		{name: "unknown finding id", raw: verifierRefuterJSON(t, facadeRefuterResult{RequestHash: request.RequestHash, Results: unknownFinding})},
		{name: "outcome outside enum", raw: verifierRefuterJSON(t, facadeRefuterResult{RequestHash: request.RequestHash, Results: badOutcome})},
		{name: "missing proof refs", raw: verifierRefuterJSON(t, facadeRefuterResult{RequestHash: request.RequestHash, Results: missingProof})},
		{name: "empty proof refs", raw: verifierRefuterJSON(t, facadeRefuterResult{RequestHash: request.RequestHash, Results: emptyProof})},
		{name: "placeholder proof refs", raw: verifierRefuterJSON(t, facadeRefuterResult{RequestHash: request.RequestHash, Results: placeholderProof})},
		{name: "duplicate finding", raw: verifierRefuterJSON(t, facadeRefuterResult{RequestHash: request.RequestHash, Results: duplicate})},
		{name: "partial coverage", raw: verifierRefuterJSON(t, facadeRefuterResult{RequestHash: request.RequestHash, Results: all[:len(all)-1]})},
		{name: "empty results", raw: verifierRefuterJSON(t, facadeRefuterResult{RequestHash: request.RequestHash, Results: []facadeRefuterOutcome{}})},
		{name: "unknown top-level field", raw: verifierRefuterJSON(t, map[string]any{"refuter_request_hash": request.RequestHash, "results": all, "schema": "https://gentle-ai.dev/schema/review/refuter/v1"})},
		{name: "malformed json", raw: []byte(`{"refuter_request_hash":`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			bargs := test.bargs
			if bargs == nil {
				bargs = binding
			}
			raw := test.raw
			if raw == nil {
				raw = verifierRefuterJSON(t, facadeRefuterResult{RequestHash: request.RequestHash, Results: all})
			}
			input := writeReviewCLIRawInput(t, raw)
			before := verifierAuthorityDigest(t, repo)
			args := append(append([]string{"capture-refuter"}, bargs...), "--agent", string(model.AgentOpenCode), "--input", input)
			if err := RunReview(args, &bytes.Buffer{}); err == nil {
				t.Fatalf("capture-refuter accepted %s", test.name)
			}
			if after := verifierAuthorityDigest(t, repo); after != before {
				t.Fatalf("refused capture mutated authority: %s -> %s", before, after)
			}
			current, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if current.State.State != reviewtransaction.StateReviewing || current.State.CapturePhaseRevision != record.State.CapturePhaseRevision {
				t.Fatalf("refused capture moved authority: state=%q revision=%q", current.State.State, current.State.CapturePhaseRevision)
			}
			if _, found := current.State.AdmittedRoleResult(reviewtransaction.CompactRoleRefuter, record.State.CapturePhaseRevision, record.State.InitialSnapshot.Identity, request.RequestHash); found {
				t.Fatal("refused capture persisted a refuter result")
			}
		})
	}
	t.Run("input with execute", func(t *testing.T) {
		input := writeReviewCLIRawInput(t, verifierRefuterJSON(t, facadeRefuterResult{RequestHash: request.RequestHash, Results: all}))
		before := verifierAuthorityDigest(t, repo)
		args := append(append([]string{"capture-refuter"}, binding...), "--agent", string(model.AgentOpenCode), "--input", input, "--execute=true")
		if err := RunReview(args, &bytes.Buffer{}); err == nil {
			t.Fatal("capture-refuter accepted --input with --execute")
		}
		if after := verifierAuthorityDigest(t, repo); after != before {
			t.Fatal("refused --input+--execute mutated authority")
		}
	})
	t.Run("input with materialize", func(t *testing.T) {
		input := writeReviewCLIRawInput(t, verifierRefuterJSON(t, facadeRefuterResult{RequestHash: request.RequestHash, Results: all}))
		before := verifierAuthorityDigest(t, repo)
		args := append(append([]string{"capture-refuter"}, binding...), "--agent", string(model.AgentOpenCode), "--input", input, "--materialize=true")
		if err := RunReview(args, &bytes.Buffer{}); err == nil {
			t.Fatal("capture-refuter accepted --input with --materialize")
		}
		if after := verifierAuthorityDigest(t, repo); after != before {
			t.Fatal("refused --input+--materialize mutated authority")
		}
	})
	t.Run("opencode without input", func(t *testing.T) {
		before := verifierAuthorityDigest(t, repo)
		args := append(append([]string{"capture-refuter"}, binding...), "--agent", string(model.AgentOpenCode))
		if err := RunReview(args, &bytes.Buffer{}); err == nil {
			t.Fatal("capture-refuter accepted opencode without --input")
		}
		if after := verifierAuthorityDigest(t, repo); after != before {
			t.Fatal("refused opencode capture without --input mutated authority")
		}
	})
	t.Run("opencode materialize", func(t *testing.T) {
		before := verifierAuthorityDigest(t, repo)
		args := append(append([]string{"capture-refuter"}, binding...), "--agent", string(model.AgentOpenCode), "--materialize=true")
		if err := RunReview(args, &bytes.Buffer{}); err == nil {
			t.Fatal("capture-refuter accepted opencode --materialize")
		}
		if after := verifierAuthorityDigest(t, repo); after != before {
			t.Fatal("refused opencode --materialize mutated authority")
		}
	})
}

func TestVerifierRefuterInputAdvancesOnCorroboration(t *testing.T) {
	repo, store, record, binding, request := verifierRefuterFixture(t)
	input := writeReviewCLIRawInput(t, verifierRefuterJSON(t, facadeRefuterResult{
		RequestHash: request.RequestHash, Results: verifierRefuterResults(request, "corroborated"),
	}))
	var output bytes.Buffer
	args := append(append([]string{"capture-refuter"}, binding...), "--agent", string(model.AgentOpenCode), "--input", input)
	if err := RunReview(args, &output); err != nil {
		t.Fatalf("capture-refuter corroborated: %v\n%s", err, output.String())
	}
	current, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if current.State.State != reviewtransaction.StateCorrectionRequired {
		t.Fatalf("state = %q, want correction_required", current.State.State)
	}
	if _, found := current.State.AdmittedRoleResult(reviewtransaction.CompactRoleRefuter, record.State.CapturePhaseRevision, record.State.InitialSnapshot.Identity, request.RequestHash); !found {
		t.Fatal("admitted refuter result missing")
	}
	transition, _ := frozenRuntimeStatusTransition(t, repo, current.State.LineageID)
	if transition.ReasonCode != "correction_plan_required" {
		t.Fatalf("next transition = %q, want correction_plan_required", transition.ReasonCode)
	}
}

func TestVerifierRefuterInputAdvancesOnRefutation(t *testing.T) {
	repo, store, _, binding, request := verifierRefuterFixture(t)
	input := writeReviewCLIRawInput(t, verifierRefuterJSON(t, facadeRefuterResult{
		RequestHash: request.RequestHash, Results: verifierRefuterResults(request, "refuted"),
	}))
	var output bytes.Buffer
	args := append(append([]string{"capture-refuter"}, binding...), "--agent", string(model.AgentOpenCode), "--input", input)
	if err := RunReview(args, &output); err != nil {
		t.Fatalf("capture-refuter refuted: %v\n%s", err, output.String())
	}
	current, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if current.State.State != reviewtransaction.StateApproved {
		t.Fatalf("state = %q, want approved", current.State.State)
	}
	transition, _ := frozenRuntimeStatusTransition(t, repo, current.State.LineageID)
	if transition.ReasonCode != "approved_acknowledgement_required" {
		t.Fatalf("next transition = %q, want approved_acknowledgement_required", transition.ReasonCode)
	}
}

func TestVerifierRefuterStatusKeepsExternalRoleForm(t *testing.T) {
	repo, _, record, _, _ := verifierRefuterFixture(t)
	transition, _ := frozenRuntimeStatusTransition(t, repo, record.State.LineageID)
	if transition.ReasonCode != "provider_refuter_required" || transition.Collect == nil || len(transition.Collect.Inputs) != 1 {
		t.Fatalf("transition = %#v", transition)
	}
	input := transition.Collect.Inputs[0]
	if input.CaptureOperation != "external.run_provider_role" || input.Submission != nil {
		t.Fatalf("OpenCode refuter input = %q submission=%v, want external.run_provider_role without a submission descriptor", input.CaptureOperation, input.Submission)
	}
	names := make([]string, 0, len(input.Arguments))
	for _, argument := range input.Arguments {
		names = append(names, argument.Name)
	}
	want := []string{"lineage", "expected-revision", "target", "repository-context", "agent", "role"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("arguments = %v, want %v", names, want)
	}
}
