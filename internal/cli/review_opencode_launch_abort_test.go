package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/gentleman-programming/gentle-ai/v5/internal/reviewtransaction"
)

// S1b: a host-reported provider launch abort is a definite outcome for that
// exact lens slot: Go declares it unachievable and withdraws the declaration,
// so STATUS and a relaunch offer the slot again. Uncertain outcomes keep the
// claim (issue #6368 invariant S2).
func TestOpenCodeLaunchAbortedSignalReleasesOnlyItsLensSlot(t *testing.T) {
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
	for _, test := range []struct {
		name         string
		errorCode    string
		cleanEOF     bool
		dispatchable bool
	}{
		{name: "provider_launch_aborted", errorCode: "opencode_task_launch_aborted", dispatchable: true},
		{name: "host_output_unavailable_keeps_claim", errorCode: "opencode_task_host_output_unavailable", dispatchable: false},
		{name: "clean_eof_keeps_claim", cleanEOF: true, dispatchable: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo, started, _, _ := newArtifactReview(t, true)
			var output bytes.Buffer
			if err := RunReview([]string{"status", "--cwd", repo, "--lineage", started.LineageID,
				"--contract", ReviewIntegrationContractV2, "--agent", "opencode", "--next-transition"}, &output); err != nil {
				t.Fatal(err)
			}
			var status ReviewTargetStatusResult
			decodeStrictReviewJSON(t, output.Bytes(), &status)
			inputs := status.NextTransition.Collect.Inputs
			if len(inputs) != 4 {
				t.Fatalf("selected lens inputs = %d, want 4", len(inputs))
			}
			starts := make([]openCodeTransportEnvelope, len(inputs))
			for index, input := range inputs {
				starts[index] = openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema,
					Operation: "start", Agent: input.ProviderTask.Agent, Prompt: input.ProviderTask.Prompt}
			}
			relay := startOpenCodeDuplicateRelayProcess(t, shim, host, starts[0])
			prompt := relay.readFrame(t)
			if !openCodeDuplicateDispatchable(prompt) {
				t.Fatalf("fresh slot did not dispatch: %s/%s", prompt.Operation, prompt.Error)
			}
			if !test.cleanEOF {
				relay.send(t, openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema,
					Operation: "complete", Nonce: prompt.Nonce, Error: test.errorCode})
			}
			relay.closeInput(t)
			var refused openCodeTransportRefusedFrame
			if err := relay.stdout.Decode(&refused); err != nil {
				t.Fatalf("decode refusal: %v", err)
			}
			if refused.Operation != "refused" || refused.Error != "provider_failed" {
				t.Fatalf("abort refusal = %#v, want provider_failed", refused)
			}
			if code := relay.wait(t); code != 1 {
				t.Fatalf("abort relay exit = %d, want 1", code)
			}
			again := startOpenCodeDuplicateRelayProcess(t, shim, host, starts[0])
			if test.dispatchable {
				if relaunched := again.readFrame(t); !openCodeDuplicateDispatchable(relaunched) {
					t.Fatalf("relaunch after provider launch abort = %s/%s, want dispatchable", relaunched.Operation, relaunched.Error)
				}
				if code := closeOpenCodeRelayAfterRefusal(t, again); code != 1 {
					t.Fatalf("relaunch exit = %d, want 1", code)
				}
				store, err := reviewtransaction.CompactAuthoritativeStore(t.Context(), repo, started.LineageID)
				if err != nil {
					t.Fatal(err)
				}
				record, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				if len(record.State.UnachievableLensAttempts) != 0 {
					t.Fatalf("withdrawn declaration left behind: %#v", record.State.UnachievableLensAttempts)
				}
			} else {
				assertOpenCodeV2ReservationRefusal(t, again, "lens_already_in_progress",
					"opencode_review_transport_lens_already_in_progress: this lens slot is reserved; the previous dispatch outcome may be unresolved")
			}
			// Sibling slots keep their own independent reservations.
			sibling := startOpenCodeDuplicateRelayProcess(t, shim, host, starts[1])
			if prompt := sibling.readFrame(t); !openCodeDuplicateDispatchable(prompt) {
				t.Fatalf("sibling slot = %s/%s, want dispatchable", prompt.Operation, prompt.Error)
			}
			if code := closeOpenCodeRelayAfterRefusal(t, sibling); code != 1 {
				t.Fatalf("sibling exit = %d, want 1", code)
			}
			if strings.Contains(refused.Error, "RAW") {
				t.Fatal("abort refusal leaked text")
			}
		})
	}
}
