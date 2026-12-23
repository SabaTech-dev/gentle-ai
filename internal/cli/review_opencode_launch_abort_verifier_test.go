package cli

import (
	"bytes"
	"testing"

	"github.com/gentleman-programming/gentle-ai/v5/internal/reviewtransaction"
)

// S1b: independent verifier probes for the bounded launch-abort release.

type verifierRelayFixture struct {
	shim      string
	host      string
	repo      string
	lineage   string
	starts    []openCodeTransportEnvelope
	inputs    []ReviewTransitionInput
}

func verifierNewRelayFixture(t *testing.T) verifierRelayFixture {
	t.Helper()
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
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
	return verifierRelayFixture{shim: shim, host: host, repo: repo, lineage: started.LineageID, starts: starts, inputs: inputs}
}

func (fixture verifierRelayFixture) state(t *testing.T) reviewtransaction.CompactRecord {
	t.Helper()
	store, err := reviewtransaction.CompactAuthoritativeStore(t.Context(), fixture.repo, fixture.lineage)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func (fixture verifierRelayFixture) start(t *testing.T, index int) *openCodeDuplicateRelayProcess {
	t.Helper()
	return startOpenCodeDuplicateRelayProcess(t, fixture.shim, fixture.host, fixture.starts[index])
}

func verifierExpectAbortRefusal(t *testing.T, relay *openCodeDuplicateRelayProcess) {
	t.Helper()
	relay.closeInput(t)
	var refused openCodeTransportRefusedFrame
	if err := relay.stdout.Decode(&refused); err != nil {
		t.Fatal(err)
	}
	if refused.Operation != "refused" || refused.Error != "provider_failed" {
		t.Fatalf("refusal = %#v, want provider_failed", refused)
	}
	if code := relay.wait(t); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
}

func verifierExpectReserved(t *testing.T, fixture verifierRelayFixture, index int) {
	t.Helper()
	again := fixture.start(t, index)
	assertOpenCodeV2ReservationRefusal(t, again, "lens_already_in_progress",
		"opencode_review_transport_lens_already_in_progress: this lens slot is reserved; the previous dispatch outcome may be unresolved")
}

func TestVerifierLaunchAbortReleasesOnlyItsSlot(t *testing.T) {
	t.Run("genuine launch abort", func(t *testing.T) {
		fixture := verifierNewRelayFixture(t)
		relay := fixture.start(t, 0)
		prompt := relay.readFrame(t)
		if !openCodeDuplicateDispatchable(prompt) {
			t.Fatalf("fresh slot did not dispatch: %s/%s", prompt.Operation, prompt.Error)
		}
		relay.send(t, openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema,
			Operation: "complete", Nonce: prompt.Nonce, Error: "opencode_task_launch_aborted"})
		verifierExpectAbortRefusal(t, relay)
		if record := fixture.state(t); len(record.State.UnachievableLensAttempts) != 0 {
			t.Fatalf("withdrawn declaration left behind: %#v", record.State.UnachievableLensAttempts)
		}
		var output bytes.Buffer
		if err := RunReview([]string{"status", "--cwd", fixture.repo, "--lineage", fixture.lineage,
			"--contract", ReviewIntegrationContractV2, "--agent", "opencode", "--next-transition"}, &output); err != nil {
			t.Fatal(err)
		}
		var status ReviewTargetStatusResult
		decodeStrictReviewJSON(t, output.Bytes(), &status)
		if len(status.NextTransition.Collect.Inputs) != 4 {
			t.Fatalf("after abort inputs = %d, want 4", len(status.NextTransition.Collect.Inputs))
		}
		if status.NextTransition.Collect.Inputs[0].ProviderTask.Prompt != fixture.inputs[0].ProviderTask.Prompt {
			t.Fatal("abort changed the STATUS binding offered for the released slot")
		}
		relaunch := fixture.start(t, 0)
		if frame := relaunch.readFrame(t); !openCodeDuplicateDispatchable(frame) {
			t.Fatalf("relaunch after abort = %s/%s, want dispatchable", frame.Operation, frame.Error)
		}
		if code := closeOpenCodeRelayAfterRefusal(t, relaunch); code != 1 {
			t.Fatalf("relaunch exit = %d, want 1", code)
		}
	})
	t.Run("uncertain host error keeps claim", func(t *testing.T) {
		fixture := verifierNewRelayFixture(t)
		relay := fixture.start(t, 0)
		prompt := relay.readFrame(t)
		if !openCodeDuplicateDispatchable(prompt) {
			t.Fatalf("fresh slot did not dispatch: %s/%s", prompt.Operation, prompt.Error)
		}
		relay.send(t, openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema,
			Operation: "complete", Nonce: prompt.Nonce, Error: "opencode_task_host_output_unavailable"})
		verifierExpectAbortRefusal(t, relay)
		verifierExpectReserved(t, fixture, 0)
	})
	t.Run("clean EOF keeps claim", func(t *testing.T) {
		fixture := verifierNewRelayFixture(t)
		relay := fixture.start(t, 0)
		prompt := relay.readFrame(t)
		if !openCodeDuplicateDispatchable(prompt) {
			t.Fatalf("fresh slot did not dispatch: %s/%s", prompt.Operation, prompt.Error)
		}
		if code := closeOpenCodeRelayAfterRefusal(t, relay); code != 1 {
			t.Fatalf("clean EOF exit = %d, want 1", code)
		}
		verifierExpectReserved(t, fixture, 0)
	})
	t.Run("wrong nonce launch abort keeps claim", func(t *testing.T) {
		fixture := verifierNewRelayFixture(t)
		relay := fixture.start(t, 0)
		prompt := relay.readFrame(t)
		if !openCodeDuplicateDispatchable(prompt) {
			t.Fatalf("fresh slot did not dispatch: %s/%s", prompt.Operation, prompt.Error)
		}
		relay.send(t, openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema,
			Operation: "complete", Nonce: "wrong-nonce", Error: "opencode_task_launch_aborted"})
		relay.closeInput(t)
		var refused openCodeTransportRefusedFrame
		if err := relay.stdout.Decode(&refused); err != nil {
			t.Fatal(err)
		}
		if refused.Operation != "refused" || refused.Error != "envelope_invalid" {
			t.Fatalf("wrong nonce refusal = %#v, want envelope_invalid", refused)
		}
		if code := relay.wait(t); code != 1 {
			t.Fatalf("wrong nonce exit = %d, want 1", code)
		}
		verifierExpectReserved(t, fixture, 0)
	})
	t.Run("sibling reservation untouched", func(t *testing.T) {
		fixture := verifierNewRelayFixture(t)
		sibling := fixture.start(t, 1)
		if prompt := sibling.readFrame(t); !openCodeDuplicateDispatchable(prompt) {
			t.Fatalf("sibling did not dispatch: %s/%s", prompt.Operation, prompt.Error)
		}
		relay := fixture.start(t, 0)
		prompt := relay.readFrame(t)
		if !openCodeDuplicateDispatchable(prompt) {
			t.Fatalf("slot did not dispatch: %s/%s", prompt.Operation, prompt.Error)
		}
		relay.send(t, openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema,
			Operation: "complete", Nonce: prompt.Nonce, Error: "opencode_task_launch_aborted"})
		verifierExpectAbortRefusal(t, relay)
		duplicate := fixture.start(t, 1)
		assertOpenCodeV2ReservationRefusal(t, duplicate, "lens_already_in_progress",
			"opencode_review_transport_lens_already_in_progress: this lens slot is reserved; the previous dispatch outcome may be unresolved")
		if code := closeOpenCodeRelayAfterRefusal(t, sibling); code != 1 {
			t.Fatalf("sibling exit = %d, want 1", code)
		}
	})
}
