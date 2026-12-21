package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gentleman-programming/gentle-ai/v5/internal/reviewtransaction"
)

func openCodeV2ReservationTestShim(t *testing.T) string {
	t.Helper()
	if testing.Short() || runtime.GOOS == "windows" {
		t.Skip("requires git fixtures and the Unix relay subprocess shim")
	}
	reviewEnabledHome(t)
	stubOpenCodeReviewRuntimeVersion(t, "2.4.2", openCodeRelayContractV2)
	versionProbe := filepath.Join(t.TempDir(), "opencode-version")
	if err := os.WriteFile(versionProbe, []byte("#!/bin/sh\n[ \"$#\" -eq 1 ] && [ \"$1\" = --version ] || exit 1\nprintf '2.4.2\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return openCodeV2HostShim(t, openCodeV2HostInputs{host: versionProbe}, openCodeV2GateReal)
}

func assertOpenCodeV2ReservationRefusal(t *testing.T, relay *openCodeDuplicateRelayProcess, reason, stderr string) {
	t.Helper()
	// The relay must respond and exit with stdin still open. There is no
	// queued start or completion to send to this non-owner.
	got := relay.readFrame(t)
	want := openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "refused", Error: reason}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("frame = %s/%s (prompt=%t nonce=%t output=%t), want exactly %s/%s", got.Operation, got.Error, got.Prompt != "", got.Nonce != "", got.Output != nil, want.Operation, want.Error)
	}
	if code := relay.wait(t); code != 1 || relay.stderr.String() != stderr+"\n" {
		t.Fatalf("refusal: exit=%d stderr=%q; want exit=1 stderr=%q", code, relay.stderr.String(), stderr+"\n")
	}
}

// A V2 relay always ends a refusal with one bounded refused frame. Consume it
// before waiting so the process can exit with stdin closed.
func closeOpenCodeRelayAfterRefusal(t *testing.T, relay *openCodeDuplicateRelayProcess) int {
	t.Helper()
	relay.closeInput(t)
	var refused openCodeTransportRefusedFrame
	if err := relay.stdout.Decode(&refused); err != nil {
		t.Fatalf("expected a refused frame after closing relay stdin: %v", err)
	}
	if refused.Operation != "refused" {
		t.Fatalf("frame = %s/%s, want refused", refused.Operation, refused.Error)
	}
	return relay.wait(t)
}

func TestOpenCodeV2DispatchReservationKeepsSiblingLensesIndependent(t *testing.T) {
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
	repo, started, store, record := newArtifactReview(t, true)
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
	start := func(frame openCodeTransportEnvelope) (*openCodeDuplicateRelayProcess, openCodeTransportEnvelope) {
		t.Helper()
		relay := startOpenCodeDuplicateRelayProcess(t, shim, host, frame)
		prompt := relay.readFrame(t)
		if !openCodeDuplicateDispatchable(prompt) {
			t.Fatalf("expected a dispatchable prompt for %s, got %s/%s", frame.Agent, prompt.Operation, prompt.Error)
		}
		return relay, prompt
	}
	complete := func(relay *openCodeDuplicateRelayProcess, prompt openCodeTransportEnvelope, raw string) string {
		t.Helper()
		relay.send(t, openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "complete", Nonce: prompt.Nonce, Output: &raw})
		relay.closeInput(t)
		result := relay.readFrame(t)
		if code := relay.wait(t); code != 0 || result.Operation != "result" || result.Output == nil || relay.stderr.Len() != 0 {
			t.Fatalf("completion: exit=%d operation=%q stderr=%q", code, result.Operation, relay.stderr.String())
		}
		return *result.Output
	}
	payload := func(order int) string {
		return string(admittedReviewerPayloadForTest(t, repo, record, starts[order].Agent, order))
	}
	publicStatus := func() []byte {
		return frozenCollectEnvelope(t, explicitFrozenReviewingStatus(t, repo, started.LineageID))
	}
	before := publicStatus()
	first, firstPrompt := start(starts[0])
	second, secondPrompt := start(starts[1])
	// An exact Go-issued prompt keeps the existing non-capturing pass-through;
	// a host-authored copy or padding still addresses the original slot.
	reintercepted := starts[0]
	reintercepted.Prompt = firstPrompt.Prompt
	pass, prompt := start(reintercepted)
	if prompt.Prompt != firstPrompt.Prompt || complete(pass, prompt, payload(0)) != payload(0) || !bytes.Equal(publicStatus(), before) {
		t.Fatal("re-interception did not pass through exact bytes without capture")
	}
	assertBusy := func(start openCodeTransportEnvelope) {
		t.Helper()
		assertOpenCodeV2ReservationRefusal(t, startOpenCodeDuplicateRelayProcess(t, shim, host, start),
			"lens_already_in_progress", "opencode_review_transport_lens_already_in_progress: this lens slot is reserved; the previous dispatch outcome may be unresolved")
	}
	changedHostPrompt := reintercepted
	changedHostPrompt.Prompt += "\nnot a byte-exact replay"
	assertBusy(changedHostPrompt)
	if !bytes.Equal(publicStatus(), before) {
		t.Fatal("dispatches or refusal changed public STATUS before a capture")
	}
	var artifact reviewResultArtifact
	decodeStrictReviewJSON(t, []byte(complete(second, secondPrompt, payload(1))), &artifact)
	afterSibling := publicStatus()
	if artifact.Lens != starts[1].Agent || bytes.Equal(afterSibling, before) {
		t.Fatal("sibling capture did not commit its own slot")
	}
	assertBusy(starts[0])
	if !bytes.Equal(publicStatus(), afterSibling) {
		t.Fatal("same slot became dispatchable after a sibling changed the record revision")
	}
	assertOpenCodeV2ReservationRefusal(t, startOpenCodeDuplicateRelayProcess(t, shim, host, starts[1]),
		"stale_authority", "opencode_review_transport_binding_invalid: Task does not match an uncollected lens slot")
	complete(first, firstPrompt, payload(0))
	third, thirdPrompt := start(starts[2])
	complete(third, thirdPrompt, payload(2))
	last, lastPrompt := start(starts[3])
	var closure reviewLastEventClosureResult
	decodeStrictReviewJSON(t, []byte(complete(last, lastPrompt, payload(3))), &closure)
	if closure.State != reviewtransaction.StateApproved || closure.Acknowledgement == nil {
		t.Fatalf("terminal closure = %#v", closure)
	}
	terminal := explicitFrozenReviewingStatus(t, repo, started.LineageID)
	if terminal.NextTransition == nil || terminal.NextTransition.Collect != nil {
		t.Fatal("committed terminal STATUS did not stop lens collection")
	}
	assertApprovedCompactAuthorityBurned(t, store, started.LineageID)
}

func TestOpenCodeV2DispatchReservationDoesNotInferHostStop(t *testing.T) {
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
	for _, outcome := range []string{"abrupt_exit", "ambiguous_error", "unadmitted_output"} {
		t.Run(outcome, func(t *testing.T) {
			repo, started, store, record := newArtifactReview(t, false)
			task := openCodeV2StatusProviderTask(t, repo, started.LineageID)
			start := openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "start", Agent: task.Agent, Prompt: task.Prompt}
			status := func() []byte {
				return frozenCollectEnvelope(t, explicitFrozenReviewingStatus(t, repo, started.LineageID))
			}
			before := status()
			relay := startOpenCodeDuplicateRelayProcess(t, shim, host, start)
			prompt := relay.readFrame(t)
			if !openCodeDuplicateDispatchable(prompt) {
				t.Fatal("fresh canonical slot did not dispatch")
			}
			if outcome == "abrupt_exit" {
				if err := relay.cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				if code := relay.wait(t); code != -1 || relay.stderr.Len() != 0 {
					t.Fatalf("killed relay: exit=%d stderr=%q", code, relay.stderr.String())
				}
			} else {
				completion := openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "complete", Nonce: prompt.Nonce}
				reason := "provider_failed"
				stderr := "opencode_task_transport_failed: OpenCode Task transport did not produce a capturable reviewer result; run `gentle-ai review status --cwd <repo> --contract gentle-ai.review-integration/v2 --next-transition` before retrying"
				if outcome == "ambiguous_error" {
					completion.Error = "host-stopped" // Arbitrary completion.error text proves nothing.
				} else {
					bad := "<task id=\"child\" state=\"completed\">\n<task_result>\n\n</task_result>\n</task>"
					completion.Output = &bad
					reason, stderr = "output_refused", "opencode_task_output_empty: the reviewer Task completed without producing a result"
				}
				relay.send(t, completion)
				relay.closeInput(t)
				assertOpenCodeV2ReservationRefusal(t, relay, reason, stderr)
			}
			if !bytes.Equal(status(), before) {
				t.Fatal("uncertain outcome changed public STATUS")
			}
			assertOpenCodeV2ReservationRefusal(t, startOpenCodeDuplicateRelayProcess(t, shim, host, start),
				"lens_already_in_progress", "opencode_review_transport_lens_already_in_progress: this lens slot is reserved; the previous dispatch outcome may be unresolved")
			if !bytes.Equal(status(), before) {
				t.Fatal("duplicate changed public STATUS")
			}
			if outcome == "ambiguous_error" {
				// The reservation gates dispatch, not the existing native capture.
				captureFrozenReviewerResults(t, repo, record, 1)
				if bytes.Equal(status(), before) {
					t.Fatal("bound native capture did not advance public STATUS")
				}
				assertApprovedCompactAuthorityBurned(t, store, started.LineageID)
			}
		})
	}
}

// A definite admission rejection resolves the dispatch: the slot must be
// released so the exact binding STATUS re-offers can be launched again (#6368).
func TestOpenCodeV2DispatchReservationReleasedAfterAdmissionRefusal(t *testing.T) {
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
	repo, started, _, _ := newArtifactReview(t, false)
	task := openCodeV2StatusProviderTask(t, repo, started.LineageID)
	start := openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "start", Agent: task.Agent, Prompt: task.Prompt}
	status := func() []byte {
		return frozenCollectEnvelope(t, explicitFrozenReviewingStatus(t, repo, started.LineageID))
	}
	before := status()

	relay := startOpenCodeDuplicateRelayProcess(t, shim, host, start)
	prompt := relay.readFrame(t)
	if !openCodeDuplicateDispatchable(prompt) {
		t.Fatalf("fresh slot did not dispatch: %s/%s", prompt.Operation, prompt.Error)
	}
	invalid := `{"lens":"` + task.Agent + `","inspection":{},"findings":null,"evidence":null}`
	relay.send(t, openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "complete", Nonce: prompt.Nonce, Output: &invalid})
	relay.closeInput(t)
	var refused openCodeTransportRefusedFrame
	if err := relay.stdout.Decode(&refused); err != nil {
		t.Fatalf("decode refusal: %v", err)
	}
	if refused.Operation != "refused" || refused.Error != "output_refused" || refused.Cause != "result_schema_violation" {
		t.Fatalf("refusal = %#v, want output_refused/result_schema_violation", refused)
	}
	if code := relay.wait(t); code != 1 {
		t.Fatalf("refusal exit = %d, want 1", code)
	}
	if strings.Contains(relay.stderr.String(), invalid) {
		t.Fatalf("refusal stderr leaked reviewer bytes: %q", relay.stderr.String())
	}
	if !bytes.Equal(status(), before) {
		t.Fatal("admission refusal changed public STATUS")
	}

	again := startOpenCodeDuplicateRelayProcess(t, shim, host, start)
	if relaunched := again.readFrame(t); !openCodeDuplicateDispatchable(relaunched) {
		t.Fatalf("relaunch after rejection = %s/%s, want a dispatchable prompt", relaunched.Operation, relaunched.Error)
	}
	if code := closeOpenCodeRelayAfterRefusal(t, again); code != 1 {
		t.Fatalf("relaunch exit = %d, want 1", code)
	}
	if !bytes.Equal(status(), before) {
		t.Fatal("relaunch changed public STATUS")
	}
}

func openCodeV2LegacyDispatchSlot(t *testing.T, store reviewtransaction.CompactStore, record reviewtransaction.CompactRecord, lens string) string {
	t.Helper()
	key := sha256.Sum256([]byte(record.State.CapturePhaseRevision + "\x00" + record.State.InitialSnapshot.Identity + "\x00" + lens))
	return filepath.Join(store.Dir, "opencode-dispatch", hex.EncodeToString(key[:]))
}

// A pre-fix lineage can hold an empty slot beside a later rejected-results
// record. STATUS re-offers that slot; the next dispatch must reclaim it, while
// a record that is not newer and any slot content must keep the old claim.
func TestOpenCodeV2DispatchReservationReconcilesResolvedLegacySlot(t *testing.T) {
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
	for _, scenario := range []struct {
		name         string
		recordAfter  time.Duration
		withContent  bool
		dispatchable bool
	}{
		{name: "newer_record_reclaims", recordAfter: time.Minute, dispatchable: true},
		{name: "older_record_keeps_claim", recordAfter: -time.Hour},
		{name: "slot_content_keeps_claim", recordAfter: time.Minute, withContent: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			repo, started, store, record := newArtifactReview(t, false)
			task := openCodeV2StatusProviderTask(t, repo, started.LineageID)
			slot := openCodeV2LegacyDispatchSlot(t, store, record, task.Agent)
			if err := os.MkdirAll(slot, 0o700); err != nil {
				t.Fatal(err)
			}
			if scenario.withContent {
				if err := os.WriteFile(filepath.Join(slot, "unexpected"), []byte("unchanged"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			path, err := writeReviewRejectedResult(context.Background(), repo, reviewRejectedResultMeta{
				LineageID: started.LineageID, Lens: task.Agent, Attempt: 1, Reason: "reviewer_result_not_admissible",
			}, []byte(`{"stale":true}`))
			if err != nil {
				t.Fatal(err)
			}
			base := time.Now()
			if err := os.Chtimes(slot, base, base); err != nil {
				t.Fatal(err)
			}
			after := base.Add(scenario.recordAfter)
			if err := os.Chtimes(path, after, after); err != nil {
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

// A withdrawn unachievable declaration releases the dispatch slot it stood
// in for; otherwise STATUS re-offers a slot the relay still refuses.
func TestOpenCodeV2DispatchReservationReleasedByUnachievableWithdraw(t *testing.T) {
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
	repo, started, _, _ := newArtifactReview(t, false)
	task := openCodeV2StatusProviderTask(t, repo, started.LineageID)
	start := openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "start", Agent: task.Agent, Prompt: task.Prompt}

	reserved := startOpenCodeDuplicateRelayProcess(t, shim, host, start)
	if prompt := reserved.readFrame(t); !openCodeDuplicateDispatchable(prompt) {
		t.Fatalf("fresh slot did not dispatch: %s/%s", prompt.Operation, prompt.Error)
	}
	if err := reserved.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if code := reserved.wait(t); code != -1 {
		t.Fatalf("killed relay exit = %d, want -1", code)
	}

	var status ReviewTargetStatusResult
	var rendered bytes.Buffer
	if err := RunReview([]string{"status", "--cwd", repo, "--lineage", started.LineageID,
		"--contract", ReviewIntegrationContractV2, "--agent", "opencode", "--next-transition"}, &rendered); err != nil {
		t.Fatal(err)
	}
	decodeStrictReviewJSON(t, rendered.Bytes(), &status)
	input := status.NextTransition.Collect.Inputs[0]
	binding := []string{
		"--cwd", repo, "--lineage", reviewTransitionArgumentValue(t, input, "lineage"),
		"--target", reviewTransitionArgumentValue(t, input, "target"),
		"--expected-revision", reviewTransitionArgumentValue(t, input, "expected-revision"),
		"--request-hash", input.ArtifactSubject.SubjectHash,
	}
	var declared bytes.Buffer
	if err := RunReview(append([]string{"capture-unachievable"}, append(append([]string{}, binding...), "--reason", "relay_transport_bound_exceeded")...), &declared); err != nil {
		t.Fatalf("declare unachievable: %v\n%s", err, declared.String())
	}
	var withdrawn bytes.Buffer
	if err := RunReview(append([]string{"capture-unachievable"}, append(append([]string{}, binding...), "--withdraw=true")...), &withdrawn); err != nil {
		t.Fatalf("withdraw: %v\n%s", err, withdrawn.String())
	}

	again := startOpenCodeDuplicateRelayProcess(t, shim, host, start)
	if relaunched := again.readFrame(t); !openCodeDuplicateDispatchable(relaunched) {
		t.Fatalf("relaunch after withdraw = %s/%s, want a dispatchable prompt", relaunched.Operation, relaunched.Error)
	}
	if code := closeOpenCodeRelayAfterRefusal(t, again); code != 1 {
		t.Fatalf("relaunch exit = %d, want 1", code)
	}
}

func TestOpenCodeV2DispatchReservationRefusesLinkedStorage(t *testing.T) {
	shim, host := openCodeV2ReservationTestShim(t), t.TempDir()
	repo, started, store, _ := newArtifactReview(t, false)
	task := openCodeV2StatusProviderTask(t, repo, started.LineageID)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(store.Dir, "opencode-dispatch")); err != nil {
		t.Fatal(err)
	}
	before := frozenCollectEnvelope(t, explicitFrozenReviewingStatus(t, repo, started.LineageID))
	start := openCodeTransportEnvelope{Schema: openCodeReviewTransportSchema, Operation: "start", Agent: task.Agent, Prompt: task.Prompt}
	assertOpenCodeV2ReservationRefusal(t, startOpenCodeDuplicateRelayProcess(t, shim, host, start),
		"relay_unavailable", "opencode_review_transport_reservation_unavailable: could not safely reserve the lens slot")
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("external directory changed: %d entries, err=%v", len(entries), err)
	}
	if !bytes.Equal(frozenCollectEnvelope(t, explicitFrozenReviewingStatus(t, repo, started.LineageID)), before) {
		t.Fatal("linked storage refusal changed public STATUS")
	}
}
