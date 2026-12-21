package reviewtransaction

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

const openCodeLensDispatchDirectory = "opencode-dispatch"

var (
	// refusal:by-design operator-knowledge: the original dispatcher owns this slot; a duplicate caller cannot release it.
	ErrOpenCodeLensDispatchReserved = errors.New("OpenCode lens dispatch slot is already reserved")
	// refusal:by-design operator-knowledge: the caller must obtain the current provider binding; the store cannot substitute one.
	ErrOpenCodeLensDispatchStale = errors.New("OpenCode lens dispatch does not match an uncollected slot")
)

// openCodeLensDispatchSubject is the one validation boundary shared by
// reservation and release. Both name exactly the same slot under the same
// maintenance lease and the same live reviewing authority, so a release can
// never free another lens, order, target, revision or lineage.
func (store CompactStore) openCodeLensDispatchSubject(ctx context.Context, subject ArtifactSubject) (common, dir, slot string, release func(), err error) {
	if store.repo == "" || store.maintenanceLockPath == "" || subject.LineageID != store.lineageID ||
		validateLineageID(store.lineageID) != nil {
		return "", "", "", nil, ErrOpenCodeLensDispatchStale
	}
	common = filepath.Dir(filepath.Dir(store.maintenanceLockPath))
	lineage := filepath.Join("gentle-ai", "review-transactions", "v2", store.lineageID)
	if store.Dir != filepath.Join(common, lineage) {
		return "", "", "", nil, ErrOpenCodeLensDispatchStale
	}
	if err := ensureRARDirectoryChain(common, store.Dir, lineage, 4, false, validateRARRepositoryParent); err != nil {
		return "", "", "", nil, err
	}

	maintenance, err := store.acquireReadMaintenance(ctx)
	if err != nil {
		return "", "", "", nil, err
	}
	release = func() {}
	if maintenance != nil {
		release = func() { _ = maintenance.Release() }
	}
	record, err := store.loadCompactRecordLocked()
	if err != nil {
		release()
		return "", "", "", nil, err
	}
	state := record.State
	if record.HistoricalCompat || state.State != StateReviewing || state.CapturePhaseRevision != subject.AuthorityRevision ||
		state.InitialSnapshot.Identity != subject.TargetIdentity || subject.SelectedOrder < 0 ||
		subject.SelectedOrder >= len(state.SelectedLenses) || state.SelectedLenses[subject.SelectedOrder] != subject.Lens {
		release()
		return "", "", "", nil, ErrOpenCodeLensDispatchStale
	}
	if _, captured, err := state.ActiveAdmittedLensResult(subject.SelectedOrder); err != nil {
		release()
		return "", "", "", nil, err
	} else if captured {
		release()
		return "", "", "", nil, ErrOpenCodeLensDispatchStale
	}

	key := sha256.Sum256([]byte(subject.AuthorityRevision + "\x00" + subject.TargetIdentity + "\x00" + subject.Lens))
	return common, filepath.Join(store.Dir, openCodeLensDispatchDirectory), hex.EncodeToString(key[:]), release, nil
}

// ReserveOpenCodeLensDispatch admits one first-contact V2 dispatch per native
// slot. The resolved store path supplies the repository and lineage; the
// remaining key is the capture phase, target and selected lens. An empty
// directory is enough: atomic creation is the claim, not a PID or a lease.
// Only resolved outcomes release it -- an admission refusal, a capture-unachievable
// withdrawal, or reconciled legacy evidence. A host that ended the call without
// delivering a result is not a resolved outcome.
// An uncertain outcome keeps the claim (issue #6368).
func (store CompactStore) ReserveOpenCodeLensDispatch(ctx context.Context, subject ArtifactSubject) error {
	common, dir, slot, release, err := store.openCodeLensDispatchSubject(ctx, subject)
	if err != nil {
		return err
	}
	defer release()

	// Mutations are relative to directory handles verified by a no-follow
	// walk. A symlink substituted into an ancestor must not redirect them.
	lineageRoot, err := openOpenCodeLensDispatchRoot(store.Dir, false)
	if err != nil {
		return err
	}
	defer lineageRoot.Close()
	if err := lineageRoot.Mkdir(openCodeLensDispatchDirectory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	// A previous relay may have exited after mkdir but before ACL repair.
	if err := repairAndValidatePrivateRARDirectory(dir); err != nil {
		return err
	}
	root, err := openOpenCodeLensDispatchRoot(dir, true)
	if err != nil {
		return err
	}
	defer root.Close()

	if err := root.Mkdir(slot, 0o700); errors.Is(err, os.ErrExist) {
		reclaimed, reconcileErr := reconcileResolvedLegacyOpenCodeLensDispatch(common, store, root, slot, subject)
		if reconcileErr != nil {
			return reconcileErr
		}
		if !reclaimed {
			return ErrOpenCodeLensDispatchReserved
		}
		if err := root.Mkdir(slot, 0o700); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	// Sync both entries, including when another dispatcher created the
	// reservation directory but has not yet synced its parent.
	for _, path := range []string{dir, store.Dir} {
		if err := SyncReviewDirectory(path); err != nil {
			// Nothing has been authorized for dispatch. This caller alone won
			// mkdir, and maintenance cannot remove the lineage under our lease.
			// Remove once: a later caller may claim the slot as soon as it is gone.
			if removeErr := root.Remove(slot); removeErr != nil {
				return errors.Join(err, removeErr)
			}
			return errors.Join(err, SyncReviewDirectory(dir))
		}
	}
	return nil
}

// ReleaseOpenCodeLensDispatch withdraws the first-contact claim for a dispatch
// whose outcome is resolved. It shares Reserve's validation and slot key, and
// it removes only the empty slot dir: a slot that holds content is never
// touched, and an absent slot is already released. A storage failure leaves
// the claim in place, which is safe: a later dispatch is refused, not lost.
func (store CompactStore) ReleaseOpenCodeLensDispatch(ctx context.Context, subject ArtifactSubject) error {
	_, dir, slot, release, err := store.openCodeLensDispatchSubject(ctx, subject)
	if err != nil {
		return err
	}
	defer release()
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	root, err := openOpenCodeLensDispatchRoot(dir, true)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(slot); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, path := range []string{dir, store.Dir} {
		if err := SyncReviewDirectory(path); err != nil {
			return err
		}
	}
	return nil
}

// reconcileResolvedLegacyOpenCodeLensDispatch reclaims an empty slot only when
// a rejected-results record for the same lineage and lens is strictly newer
// than the slot: that proves a pre-fix refusal already resolved the dispatch.
// A newer slot from a later uncertain dispatch, any slot content, or an
// unreadable store keeps the claim (fail closed).
func reconcileResolvedLegacyOpenCodeLensDispatch(common string, store CompactStore, root *os.Root, slot string, subject ArtifactSubject) (bool, error) {
	slotDir, err := root.Open(slot)
	if err != nil {
		return false, err
	}
	entries, err := slotDir.ReadDir(-1)
	closeErr := slotDir.Close()
	if err != nil {
		return false, err
	}
	if closeErr != nil {
		return false, closeErr
	}
	if len(entries) != 0 {
		return false, nil
	}
	info, err := root.Stat(slot)
	if err != nil {
		return false, err
	}
	evidenceDir := filepath.Join(common, "gentle-ai", "rejected-results", subject.LineageID)
	resolved, err := rejectedResultEvidenceNewerThan(evidenceDir, subject.LineageID, subject.Lens, info.ModTime())
	if err != nil || !resolved {
		return false, err
	}
	if err := root.Remove(slot); err != nil {
		return false, err
	}
	return true, SyncReviewDirectory(filepath.Join(store.Dir, openCodeLensDispatchDirectory))
}

// rejectedResultEvidenceNewerThan reads refused-result evidence without ever
// treating it as authority: only its scrubbed lineage, lens and mtime decide.
// A malformed or unreadable record proves nothing.
func rejectedResultEvidenceNewerThan(dir, lineage, lens string, cutoff time.Time) (bool, error) {
	root, err := openOpenCodeLensDispatchRoot(dir, true)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()
	directory, err := root.Open(".")
	if err != nil {
		return false, err
	}
	entries, err := directory.ReadDir(-1)
	closeErr := directory.Close()
	if err != nil {
		return false, err
	}
	if closeErr != nil {
		return false, closeErr
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		info, err := root.Stat(entry.Name())
		if err != nil {
			return false, err
		}
		if !info.ModTime().After(cutoff) {
			continue
		}
		file, err := root.Open(entry.Name())
		if err != nil {
			return false, err
		}
		var envelope struct {
			LineageID string `json:"lineage_id"`
			Lens      string `json:"lens"`
		}
		err = json.NewDecoder(io.LimitReader(file, rejectedResultEvidenceReadLimit)).Decode(&envelope)
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			continue
		}
		if envelope.LineageID == lineage && envelope.Lens == lens {
			return true, nil
		}
	}
	return false, nil
}

const rejectedResultEvidenceReadLimit = 1 << 20

func openOpenCodeLensDispatchRoot(dir string, private bool) (*os.Root, error) {
	checked, err := openRARPathNoFollow(dir, true)
	if err != nil {
		return nil, err
	}
	defer checked.Close()
	info, err := checked.Stat()
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || private && !privateOpenRARPathSafe(checked, info) || !private && !rarRepositoryOpenDirectorySafe(checked, info) {
		return nil, errUnsafeRARAuthorityPath
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, errRARAuthorityPathReplaced
	}
	return root, nil
}
