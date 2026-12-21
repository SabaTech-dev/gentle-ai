package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gentleman-programming/gentle-ai/v5/internal/assets"
)

// S3: legacy reconciliation reclaims only an empty slot beside a strictly
// newer rejected-result record for the same lineage and lens, and fails closed
// for every other shape.
func TestVerifier6368LegacyReconciliationBoundaries(t *testing.T) {
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
	for _, scenario := range []struct {
		name         string
		recordAfter  time.Duration
		content      bool
		recordJSON   func(lineage, lens string) string
		dispatchable bool
	}{
		{
			name: "newer_same_record_reclaims", recordAfter: time.Minute, dispatchable: true,
			recordJSON: func(lineage, lens string) string {
				return `{"schema":"gentle-ai.review-rejected-result/v1","lineage_id":"` + lineage + `","lens":"` + lens + `"}`
			},
		},
		{
			name: "equal_mtime_keeps_claim", recordAfter: 0,
			recordJSON: func(lineage, lens string) string {
				return `{"schema":"gentle-ai.review-rejected-result/v1","lineage_id":"` + lineage + `","lens":"` + lens + `"}`
			},
		},
		{
			name: "older_record_keeps_claim", recordAfter: -time.Hour,
			recordJSON: func(lineage, lens string) string {
				return `{"schema":"gentle-ai.review-rejected-result/v1","lineage_id":"` + lineage + `","lens":"` + lens + `"}`
			},
		},
		{
			name: "slot_content_keeps_claim", recordAfter: time.Minute, content: true,
			recordJSON: func(lineage, lens string) string {
				return `{"schema":"gentle-ai.review-rejected-result/v1","lineage_id":"` + lineage + `","lens":"` + lens + `"}`
			},
		},
		{
			name: "malformed_record_keeps_claim", recordAfter: time.Minute,
			recordJSON: func(string, string) string { return `{not json` },
		},
		{
			name: "other_lens_record_keeps_claim", recordAfter: time.Minute,
			recordJSON: func(lineage, _ string) string {
				return `{"schema":"gentle-ai.review-rejected-result/v1","lineage_id":"` + lineage + `","lens":"review-risk"}`
			},
		},
		{
			name: "other_lineage_record_keeps_claim", recordAfter: time.Minute,
			recordJSON: func(_, lens string) string {
				return `{"schema":"gentle-ai.review-rejected-result/v1","lineage_id":"review-0000000000000000","lens":"` + lens + `"}`
			},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			repo, started, store, record := newArtifactReview(t, false)
			task := openCodeV2StatusProviderTask(t, repo, started.LineageID)
			slot := openCodeV2LegacyDispatchSlot(t, store, record, task.Agent)
			if err := os.MkdirAll(slot, 0o700); err != nil {
				t.Fatal(err)
			}
			if scenario.content {
				if err := os.WriteFile(filepath.Join(slot, "unexpected"), []byte("unchanged"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			seed, err := writeReviewRejectedResult(t.Context(), repo, reviewRejectedResultMeta{
				LineageID: started.LineageID, Lens: task.Agent, Attempt: 1, Reason: "reviewer_result_not_admissible",
			}, []byte(`{"stale":true}`))
			if err != nil {
				t.Fatal(err)
			}
			evidence := seed
			if scenario.recordJSON != nil {
				evidence = filepath.Join(filepath.Dir(seed), "verifier-evidence.json")
				if err := os.WriteFile(evidence, []byte(scenario.recordJSON(started.LineageID, task.Agent)+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(seed); err != nil {
					t.Fatal(err)
				}
			}
			base := time.Now().Add(-2 * time.Hour)
			if err := os.Chtimes(slot, base, base); err != nil {
				t.Fatal(err)
			}
			when := base.Add(scenario.recordAfter)
			if err := os.Chtimes(evidence, when, when); err != nil {
				t.Fatal(err)
			}
			start := openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "start", Agent: task.Agent, Prompt: task.Prompt}
			relay := startOpenCodeDuplicateRelayProcess(t, shim, host, start)
			frame := relay.readFrame(t)
			if scenario.dispatchable {
				if !openCodeDuplicateDispatchable(frame) {
					t.Fatalf("resolved legacy slot = %s/%s, want dispatchable", frame.Operation, frame.Error)
				}
				if code := closeOpenCodeRelayAfterRefusal(t, relay); code != 1 {
					t.Fatalf("reclaim exit = %d, want 1", code)
				}
				return
			}
			if frame.Operation != "refused" || frame.Error != "lens_already_in_progress" {
				t.Fatalf("unresolved legacy slot = %s/%s, want lens_already_in_progress", frame.Operation, frame.Error)
			}
			if code := relay.wait(t); code != 1 || !strings.Contains(relay.stderr.String(), "lens_already_in_progress") {
				t.Fatalf("legacy refusal: exit=%d stderr=%q", code, relay.stderr.String())
			}
		})
	}
}

// S2: a clean EOF or a killed relay is an uncertain outcome and keeps the
// reservation; only a definite rejection or a withdrawal releases it.
func TestVerifier6368UncertainOutcomesKeepReservation(t *testing.T) {
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
	for _, outcome := range []string{"clean_eof", "killed"} {
		t.Run(outcome, func(t *testing.T) {
			repo, started, _, _ := newArtifactReview(t, false)
			task := openCodeV2StatusProviderTask(t, repo, started.LineageID)
			start := openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "start", Agent: task.Agent, Prompt: task.Prompt}
			status := func() []byte {
				return frozenCollectEnvelope(t, explicitFrozenReviewingStatus(t, repo, started.LineageID))
			}
			before := status()
			relay := startOpenCodeDuplicateRelayProcess(t, shim, host, start)
			if prompt := relay.readFrame(t); !openCodeDuplicateDispatchable(prompt) {
				t.Fatalf("fresh slot did not dispatch: %s/%s", prompt.Operation, prompt.Error)
			}
			if outcome == "clean_eof" {
				relay.closeInput(t)
				assertOpenCodeV2ReservationRefusal(t, relay, "provider_failed",
					"opencode_review_transport_provider_result_missing: OpenCode Task transport did not produce a capturable reviewer result; run `gentle-ai review status --cwd <repo> --contract gentle-ai.review-integration/v2 --next-transition` before retrying")
			} else {
				if err := relay.cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				if code := relay.wait(t); code != -1 {
					t.Fatalf("killed relay exit = %d, want -1", code)
				}
			}
			if !bytes.Equal(status(), before) {
				t.Fatal("uncertain outcome changed public STATUS")
			}
			assertOpenCodeV2ReservationRefusal(t, startOpenCodeDuplicateRelayProcess(t, shim, host, start),
				"lens_already_in_progress", "opencode_review_transport_lens_already_in_progress: this lens slot is reserved; the previous dispatch outcome may be unresolved")
		})
	}
}

// S5/S1: a schema-valid result refused by admission still counts as a definite
// rejection and releases the slot, while its bounded cause stays generic.
func TestVerifier6368RefusedBindingMismatchReleasesSlot(t *testing.T) {
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
	repo, started, _, _ := newArtifactReview(t, false)
	task := openCodeV2StatusProviderTask(t, repo, started.LineageID)
	start := openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "start", Agent: task.Agent, Prompt: task.Prompt}
	relay := startOpenCodeDuplicateRelayProcess(t, shim, host, start)
	prompt := relay.readFrame(t)
	if !openCodeDuplicateDispatchable(prompt) {
		t.Fatalf("fresh slot did not dispatch: %s/%s", prompt.Operation, prompt.Error)
	}
	mismatch := `{"inspection":{"status":"unavailable","paths":[],"reason":"x"},"findings":[],"evidence":["reviewed"],"subject_hash":"sha256:` + strings.Repeat("0", 64) + `"}`
	relay.send(t, openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "complete", Nonce: prompt.Nonce, Output: &mismatch})
	relay.closeInput(t)
	var refused openCodeTransportRefusedFrame
	if err := relay.stdout.Decode(&refused); err != nil {
		t.Fatalf("decode refusal: %v", err)
	}
	if refused.Operation != "refused" || refused.Error != "output_refused" || refused.Cause != "reviewer_result_not_admissible" {
		t.Fatalf("refusal = %#v, want output_refused/reviewer_result_not_admissible", refused)
	}
	if code := relay.wait(t); code != 1 {
		t.Fatalf("refusal exit = %d, want 1", code)
	}
	again := startOpenCodeDuplicateRelayProcess(t, shim, host, start)
	if relaunched := again.readFrame(t); !openCodeDuplicateDispatchable(relaunched) {
		t.Fatalf("relaunch after definite rejection = %s/%s, want dispatchable", relaunched.Operation, relaunched.Error)
	}
	if code := closeOpenCodeRelayAfterRefusal(t, again); code != 1 {
		t.Fatalf("relaunch exit = %d, want 1", code)
	}
}

// S4: withdrawing one declaration releases only its own slot; a no-op
// withdrawal (nothing removed) releases nothing.
func TestVerifier6368WithdrawReleasesOnlyItsSlotAndNoOpKeeps(t *testing.T) {
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
	repo, started, _, _ := newArtifactReview(t, true)
	var output bytes.Buffer
	if err := RunReview([]string{"status", "--cwd", repo, "--lineage", started.LineageID, "--contract", ReviewIntegrationContractV2,
		"--agent", "opencode", "--next-transition"}, &output); err != nil {
		t.Fatal(err)
	}
	var status ReviewTargetStatusResult
	decodeStrictReviewJSON(t, output.Bytes(), &status)
	inputs := status.NextTransition.Collect.Inputs
	if len(inputs) != 4 {
		t.Fatalf("selected inputs = %d, want four sibling lenses", len(inputs))
	}
	starts := make([]openCodeTransportEnvelope, len(inputs))
	for index, input := range inputs {
		starts[index] = openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "start", Agent: input.ProviderTask.Agent, Prompt: input.ProviderTask.Prompt}
	}
	// Reserve the first and second slots with killed relays (uncertain).
	for _, index := range []int{0, 1} {
		relay := startOpenCodeDuplicateRelayProcess(t, shim, host, starts[index])
		if prompt := relay.readFrame(t); !openCodeDuplicateDispatchable(prompt) {
			t.Fatalf("slot %d did not dispatch: %s/%s", index, prompt.Operation, prompt.Error)
		}
		if err := relay.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		if code := relay.wait(t); code != -1 {
			t.Fatalf("killed relay exit = %d, want -1", code)
		}
	}
	binding := []string{
		"--cwd", repo, "--lineage", reviewTransitionArgumentValue(t, inputs[0], "lineage"),
		"--target", reviewTransitionArgumentValue(t, inputs[0], "target"),
		"--expected-revision", reviewTransitionArgumentValue(t, inputs[0], "expected-revision"),
		"--request-hash", inputs[0].ArtifactSubject.SubjectHash,
	}
	declare := func(extra ...string) string {
		t.Helper()
		var rendered bytes.Buffer
		if err := RunReview(append([]string{"capture-unachievable"}, append(append([]string{}, binding...), extra...)...), &rendered); err != nil {
			t.Fatalf("capture-unachievable %v: %v\n%s", extra, err, rendered.String())
		}
		return rendered.String()
	}
	declare("--reason", "relay_transport_bound_exceeded")
	if withdrawn := declare("--withdraw=true"); !strings.Contains(withdrawn, `"withdrawn": true`) {
		t.Fatalf("withdraw response = %s, want withdrawn true", withdrawn)
	}
	sibling := startOpenCodeDuplicateRelayProcess(t, shim, host, starts[1])
	assertOpenCodeV2ReservationRefusal(t, sibling, "lens_already_in_progress",
		"opencode_review_transport_lens_already_in_progress: this lens slot is reserved; the previous dispatch outcome may be unresolved")
	relaunch := startOpenCodeDuplicateRelayProcess(t, shim, host, starts[0])
	if prompt := relaunch.readFrame(t); !openCodeDuplicateDispatchable(prompt) {
		t.Fatalf("relaunch after withdraw = %s/%s, want dispatchable", prompt.Operation, prompt.Error)
	}
	if code := closeOpenCodeRelayAfterRefusal(t, relaunch); code != 1 {
		t.Fatalf("relaunch exit = %d, want 1", code)
	}
	// The declaration is gone (withdrawn false); the live reservation must stay.
	if noop := declare("--withdraw=true"); !strings.Contains(noop, `"withdrawn": false`) {
		t.Fatalf("second withdraw response = %s, want withdrawn false", noop)
	}
	assertOpenCodeV2ReservationRefusal(t, startOpenCodeDuplicateRelayProcess(t, shim, host, starts[0]),
		"lens_already_in_progress", "opencode_review_transport_lens_already_in_progress: this lens slot is reserved; the previous dispatch outcome may be unresolved")
}

// S5: the Go refusal-cause vocabulary and the embedded V2 plugin allow-list
// carry exactly the same causes, including result_schema_violation.
func TestVerifier6368RefusalVocabularyMatchesPluginAllowList(t *testing.T) {
	source, err := assets.Read("opencode/plugins-v2/opencode-review-transport.ts")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(source, "REFUSAL_CAUSES")
	end := strings.Index(source[start:], "])")
	if start < 0 || end < 0 {
		t.Fatal("plugin REFUSAL_CAUSES set not found")
	}
	block := source[start : start+end]
	re := regexp.MustCompile(`"([a-z_]+)"`)
	var tsCauses []string
	for _, match := range re.FindAllStringSubmatch(block, -1) {
		tsCauses = append(tsCauses, match[1])
	}
	goCauses := append([]string{}, openCodeRefusalCauses...)
	sort.Strings(goCauses)
	sort.Strings(tsCauses)
	if !slices.Equal(goCauses, tsCauses) {
		t.Fatalf("Go refusal causes %v != plugin allow-list %v", goCauses, tsCauses)
	}
	if !slices.Contains(tsCauses, "result_schema_violation") {
		t.Fatal("both vocabularies must carry result_schema_violation")
	}
}
