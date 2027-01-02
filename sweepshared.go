package hakoniwa

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// errVolume reports that the shared volume failed, whatever is in the directory.
var errVolume = errors.New("hakoniwa: I/O error of the shared volume")

// janitorDirectories limits the directories, and so the mounts, of one janitor.
const janitorDirectories = 50

// sweep is a pending sweep and what happened to it so far.
type sweep struct {
	name     sharedName
	attempts int
	dead     bool
}

// sweepShared takes care of the directories of sessions that are gone.
func (m *Manager) sweepShared(ctx context.Context) {
	sweeps, err := m.pendingSweeps(ctx)
	if err != nil {
		slog.Warn("list pending sweeps", "error", err)
		return
	}
	byNamespace := map[string][]*sweep{}
	dead := 0
	for _, w := range sweeps {
		if w.dead {
			dead++
			continue
		}
		byNamespace[w.name.namespace] = append(byNamespace[w.name.namespace], w)
	}
	if dead > 0 {
		slog.Warn("shared directories were given up and need attention", "count", dead)
	}
	namespaces := make([]string, 0, len(byNamespace))
	for namespace := range byNamespace {
		namespaces = append(namespaces, namespace)
	}
	forEachOf(m.config.Shared.Parallel, namespaces, func(namespace string) {
		if ctx.Err() != nil {
			return
		}
		if err := m.sweepNamespace(ctx, namespace, byNamespace[namespace]); err != nil {
			slog.Warn("sweep shared directories", "namespace", namespace, "error", err)
		}
	})
}

// pendingSweeps lists them in the order of their keys.
func (m *Manager) pendingSweeps(ctx context.Context) ([]*sweep, error) {
	objects, err := m.config.Objects.List(ctx, pendingPrefix)
	if err != nil {
		return nil, err
	}
	var sweeps []*sweep
	failures := map[sharedName]int{}
	dead := map[sharedName]bool{}
	for _, object := range objects {
		rel := strings.TrimPrefix(object.Key, pendingPrefix)
		if path, ok := strings.CutSuffix(rel, documentSuffix); ok {
			if name, ok := parseSharedName(path); ok {
				sweeps = append(sweeps, &sweep{name: name})
				continue
			}
		}
		dir := rel[:max(strings.LastIndex(rel, "/"), 0)]
		if name, ok := parseSharedName(dir); ok {
			if object.Key == name.deadLetterKey() {
				dead[name] = true
			} else {
				failures[name]++
			}
		}
	}
	for _, w := range sweeps {
		w.attempts = failures[w.name]
		w.dead = dead[w.name] || w.attempts >= m.config.Shared.MaxAttempts
	}
	return sweeps, nil
}

// sweepNamespace sweeps what is due, with one janitor after the other. An error
// means that the rest has to wait, for a reason that is not the fault of any
// directory.
func (m *Manager) sweepNamespace(ctx context.Context, namespace string, sweeps []*sweep) error {
	due := make(map[*sweep]*pendingSweep, len(sweeps))
	for _, w := range sweeps {
		pending, err := m.due(ctx, w.name)
		if err != nil {
			slog.Warn("check pending sweep", "session_key", w.name.key, "incarnation", w.name.incarnation, "error", err)
			continue
		}
		if pending != nil {
			due[w] = pending
		}
	}
	if len(due) == 0 {
		return nil
	}
	// After that, as no sandbox starts for an incarnation that is gone. But those
	// that are being deleted may still write.
	sandboxes, err := m.config.Runtime.ListSandboxes(ctx)
	if err != nil {
		return fmt.Errorf("hakoniwa: list sandboxes: %w", err)
	}
	inUse := map[string]bool{}
	for _, ref := range sandboxes {
		inUse[ref.SharedSubPath] = true
	}
	for w := range due {
		if inUse[SharedSubPath(w.name.key, w.name.incarnation)] {
			delete(due, w)
		}
	}
	sweeps = slices.DeleteFunc(sweeps, func(w *sweep) bool { return due[w] == nil })
	for batch := range slices.Chunk(sweeps, janitorDirectories) {
		if err := m.sweepBatch(ctx, namespace, batch, due); err != nil {
			return err
		}
	}
	return nil
}

// sweepBatch sweeps one directory after the other with the same janitor.
func (m *Manager) sweepBatch(ctx context.Context, namespace string, batch []*sweep, due map[*sweep]*pendingSweep) error {
	subPaths := make([]string, 0, len(batch))
	for _, w := range batch {
		subPaths = append(subPaths, SharedSubPath(w.name.key, w.name.incarnation))
	}
	janitor, stop, err := m.startJanitor(ctx, namespace, subPaths)
	defer stop()
	if err != nil {
		return err
	}
	for _, w := range batch {
		err := m.sweepDirectory(ctx, janitor, w.name, due[w])
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if fenced := m.fenced(); fenced != nil {
			return fenced // attempts are up to the other writer now
		}
		if err == nil {
			continue
		}
		if errors.Is(err, errVolume) {
			// It may only be this directory, so the others get their chance.
			slog.Warn("shared volume fails, which does not count as an attempt",
				"session_key", w.name.key, "incarnation", w.name.incarnation, "error", err)
			continue
		}
		if recordErr := m.recordFailure(ctx, w, err); recordErr != nil {
			slog.Warn("record failed sweep", "session_key", w.name.key, "error", recordErr)
		}
		if errors.Is(err, ErrSandboxUnavailable) {
			return err // the others would fail in the same way
		}
	}
	return nil
}

// due returns the record if its incarnation is gone for good, and nil otherwise:
// a destroyed session can still be reattached. Incarnations are never reused, so
// what is due stays so.
func (m *Manager) due(ctx context.Context, name sharedName) (*pendingSweep, error) {
	body, err := m.config.Shared.states.GetRecord(ctx, name.pendingKey())
	if err != nil {
		return nil, err
	}
	var pending pendingSweep
	if err = json.Unmarshal(body, &pending); err != nil {
		return nil, err
	}
	// The ID decides which session is looked up, so it must be the right one.
	if pending.Format != pendingFormat || pending.Namespace != name.namespace || pending.Incarnation != name.incarnation ||
		SessionKey(pending.Namespace, pending.SessionID) != name.key {
		return nil, errors.New("hakoniwa: the record does not match its key")
	}
	gone, err := m.incarnationGone(ctx, &pending)
	if err != nil || !gone {
		return nil, err
	}
	return &pending, nil
}

func (m *Manager) incarnationGone(ctx context.Context, pending *pendingSweep) (bool, error) {
	if err := m.fenced(); err != nil {
		return false, err
	}
	rec, err := m.config.States.LoadState(ctx, pending.Namespace, pending.SessionID)
	if errors.Is(err, ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("hakoniwa: load session: %w", err)
	}
	return rec.Incarnation != pending.Incarnation, nil
}

// startJanitor returns a client for a new janitor. stop must be called in any case:
// a janitor whose start failed may exist nevertheless. It deletes no other janitor,
// as one of the same name may belong to another writer by now.
func (m *Manager) startJanitor(ctx context.Context, namespace string, subPaths []string) (client *agentapi.Client, stop func(), err error) {
	name := JanitorName(namespace)
	// Unique, so that neither this janitor nor its token is mistaken for another.
	epoch := time.Now().UnixNano()
	var ref *SandboxRef
	m.setJanitor(name, true)
	stop = func() {
		defer m.setJanitor(name, false)
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		var stopErr error
		if ref != nil {
			stopErr = m.config.Runtime.DeleteSandbox(stopCtx, ref)
		} else {
			stopErr = m.deleteJanitors(stopCtx, func(other *SandboxRef) bool { return other.Name == name && other.Epoch == epoch })
		}
		if stopErr != nil {
			slog.Warn("delete janitor", "namespace", namespace, "error", stopErr)
		}
	}
	// One that an earlier Manager left would be in the way.
	if err = m.deleteJanitors(ctx, func(other *SandboxRef) bool { return other.Name == name }); err != nil {
		return nil, stop, err
	}
	startCtx, cancel := context.WithTimeout(ctx, m.config.Limits.StartTimeout)
	defer cancel()
	token := PodToken(m.config.Secret, name, epoch)
	ref, err = m.config.Shared.janitors.CreateJanitor(startCtx, JanitorSpec{
		Namespace:     namespace,
		Name:          name,
		Epoch:         epoch,
		Token:         token,
		SubPaths:      subPaths,
		SnapshotBytes: m.config.Shared.SnapshotBytes,
	})
	if err != nil {
		return nil, stop, fmt.Errorf("%w: start janitor: %w", ErrSandboxUnavailable, err)
	}
	httpClient, baseURL, err := m.config.Runtime.AgentClient(ref)
	if err != nil {
		return nil, stop, fmt.Errorf("%w: %w", ErrSandboxUnavailable, err)
	}
	return agentapi.NewClient(httpClient, baseURL, agentapi.Credentials{Token: token, SessionKey: name, Epoch: epoch}), stop, nil
}

func (m *Manager) setJanitor(name string, active bool) {
	m.janitorsMu.Lock()
	defer m.janitorsMu.Unlock()
	if active {
		m.janitors[name] = struct{}{}
	} else {
		delete(m.janitors, name)
	}
}

// reclaimJanitors deletes janitors that no sweep of this Manager uses.
func (m *Manager) reclaimJanitors(ctx context.Context) error {
	if m.config.Shared == nil {
		return nil
	}
	return m.deleteJanitors(ctx, func(ref *SandboxRef) bool {
		m.janitorsMu.Lock()
		defer m.janitorsMu.Unlock()
		_, active := m.janitors[ref.Name]
		return !active
	})
}

func (m *Manager) deleteJanitors(ctx context.Context, selected func(*SandboxRef) bool) error {
	refs, err := m.config.Shared.janitors.ListJanitors(ctx)
	if err != nil {
		return fmt.Errorf("hakoniwa: list janitors: %w", err)
	}
	var errs []error
	for _, ref := range refs {
		if !selected(ref) {
			continue
		}
		if err := m.fenced(); err != nil {
			return err // it may belong to the other writer
		}
		if err := m.config.Runtime.DeleteSandbox(ctx, ref); err != nil {
			errs = append(errs, fmt.Errorf("hakoniwa: delete janitor %s: %w", ref.Name, err))
		}
	}
	return errors.Join(errs...)
}

// sweepDirectory snapshots a directory and empties it. Every step can be repeated.
func (m *Manager) sweepDirectory(ctx context.Context, janitor *agentapi.Client, name sharedName, pending *pendingSweep) error {
	ctx, cancel := context.WithTimeout(ctx, sharedSweepTimeout)
	defer cancel()
	// A snapshot with metadata is complete. If there is one, an earlier attempt
	// failed later and may have deleted a part of the directory, so what is left
	// must not replace the snapshot.
	metadata, err := m.loadSnapshot(ctx, name)
	if errors.Is(err, ErrNotFound) {
		metadata, err = m.takeSnapshot(ctx, janitor, name, pending)
	}
	if err != nil {
		return err
	}
	if metadata != nil { // otherwise there is no directory
		if err = m.verifySnapshot(ctx, metadata); err != nil {
			return err
		}
		gone, goneErr := m.incarnationGone(ctx, pending)
		if goneErr != nil {
			return goneErr
		}
		if !gone {
			return errors.New("hakoniwa: the incarnation is in use again")
		}
		if err = janitor.ClearShared(ctx, agentapi.SharedDir{SessionKey: name.key, Incarnation: name.incarnation}); err != nil {
			return fmt.Errorf("clear: %w", janitorError(err))
		}
	}
	if err = m.forgetSweep(ctx, name); err != nil {
		return err
	}
	slog.Info("swept shared directory", "session_key", name.key, "incarnation", name.incarnation, "snapshot", metadata != nil)
	return nil
}

// janitorError is agentError for requests that use the shared volume.
func janitorError(err error) error {
	if failure, ok := errors.AsType[*agentapi.Error](err); ok && failure.Code == agentapi.CodeIO {
		return fmt.Errorf("%w: %w", errVolume, err)
	}
	return agentError(err)
}

// loadSnapshot returns ErrNotFound if there is no complete snapshot.
func (m *Manager) loadSnapshot(ctx context.Context, name sharedName) (*snapshotMetadata, error) {
	body, err := m.config.Shared.states.GetRecord(ctx, name.metadataKey())
	if err != nil {
		return nil, fmt.Errorf("hakoniwa: load snapshot metadata: %w", err)
	}
	return decodeSnapshot(body, name)
}

func decodeSnapshot(body []byte, name sharedName) (*snapshotMetadata, error) {
	var metadata snapshotMetadata
	if err := json.Unmarshal(body, &metadata); err != nil {
		return nil, fmt.Errorf("hakoniwa: decode snapshot metadata: %w", err)
	}
	if metadata.Format != snapshotFormat || metadata.Namespace != name.namespace || metadata.Incarnation != name.incarnation ||
		metadata.SessionKey != name.key || SessionKey(metadata.Namespace, metadata.SessionID) != name.key ||
		!strings.HasPrefix(metadata.ArchivePath, name.archivePrefix()) {
		return nil, errors.New("hakoniwa: the snapshot metadata is not that of this directory")
	}
	return &metadata, nil
}

// takeSnapshot returns nil if there is no directory. Otherwise the snapshot is
// stored, verified and recorded.
func (m *Manager) takeSnapshot(ctx context.Context, janitor *agentapi.Client, name sharedName, pending *pendingSweep) (*snapshotMetadata, error) {
	dir := agentapi.SharedDir{SessionKey: name.key, Incarnation: name.incarnation}
	prepared, err := janitor.PrepareSnapshot(ctx, agentapi.SnapshotRequest{
		SharedDir: dir,
		MaxBytes:  m.config.Shared.SnapshotBytes,
		MaxFiles:  m.config.Limits.WorkspaceFiles,
	})
	if err != nil {
		return nil, fmt.Errorf("prepare: %w", janitorError(err))
	}
	if prepared.Missing {
		return nil, nil
	}
	defer func() {
		// The next prepare would also do that.
		discardCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if discardErr := janitor.DiscardSnapshot(discardCtx); discardErr != nil {
			slog.Warn("discard local snapshot", "session_key", name.key, "error", discardErr)
		}
	}()
	sum, err := hex.DecodeString(prepared.SHA256)
	if err != nil || len(sum) != sha256.Size || prepared.Bytes <= 0 {
		return nil, errors.New("hakoniwa: janitor described its archive wrongly")
	}
	// Every attempt has an archive of its own. Those of others are left alone, as
	// another writer may just be committing one; collectSnapshots deletes what
	// stays without metadata.
	opID := newID(opIDPrefix)
	archivePath := name.archiveKey(opID)
	presigned, err := m.config.Objects.PresignPut(ctx, archivePath, sum, prepared.Bytes, sharedSweepTimeout+presignMargin)
	if err != nil {
		return nil, fmt.Errorf("hakoniwa: presign upload: %w", err)
	}
	err = janitor.UploadSnapshot(ctx, agentapi.SnapshotUploadRequest{
		SharedDir: dir,
		URL:       presigned.URL,
		Headers:   presigned.SignedHeaders,
	})
	if err != nil {
		return nil, fmt.Errorf("upload: %w", agentError(err))
	}
	metadata := &snapshotMetadata{
		Format:          snapshotFormat,
		Namespace:       name.namespace,
		SessionID:       pending.SessionID,
		SessionKey:      name.key,
		Incarnation:     name.incarnation,
		OpID:            opID,
		ArchivePath:     archivePath,
		SHA256:          prepared.SHA256,
		Bytes:           prepared.Bytes,
		FileCount:       prepared.FileCount,
		ExcludesApplied: prepared.ExcludesApplied,
		CreatedBy:       "janitor",
		CreatedAt:       m.config.Now().UTC(),
	}
	if err = m.verifySnapshot(ctx, metadata); err != nil {
		return nil, err
	}
	if err = m.fenced(); err != nil {
		return nil, err
	}
	existing, err := m.createRecord(ctx, name.metadataKey(), metadata)
	if err != nil {
		return nil, fmt.Errorf("hakoniwa: record snapshot: %w", err)
	}
	if existing == nil {
		return metadata, nil
	}
	committed, err := decodeSnapshot(existing, name)
	if err != nil {
		return nil, err
	}
	// There was none before this attempt, so if it is not from a repeated write of
	// this one, somebody else is sweeping too.
	if committed.OpID != opID {
		return nil, m.fence(fmt.Errorf("%w: snapshot %s was committed by %s", ErrConflict, name.metadataKey(), committed.OpID))
	}
	return committed, nil
}

// verifySnapshot checks that the storage has what the metadata says.
func (m *Manager) verifySnapshot(ctx context.Context, metadata *snapshotMetadata) error {
	info, err := m.config.Objects.Head(ctx, metadata.ArchivePath)
	if err != nil {
		return fmt.Errorf("hakoniwa: verify snapshot: %w", err)
	}
	return checkStored(info, metadata.SHA256, metadata.Bytes)
}

// checkStored compares an object with what should have been uploaded. Not every
// store has a checksum to compare with.
func checkStored(info *ObjectInfo, sha256Hex string, size int64) error {
	if info.Size != size {
		return fmt.Errorf("hakoniwa: verify upload: stored %d bytes instead of %d", info.Size, size)
	}
	if sum, err := hex.DecodeString(sha256Hex); err != nil || info.SHA256 != nil && !bytes.Equal(info.SHA256, sum) {
		return errors.New("hakoniwa: verify upload: stored content has a different SHA-256")
	}
	return nil
}

// forgetSweep deletes the pending record last, so that it can be repeated.
func (m *Manager) forgetSweep(ctx context.Context, name sharedName) error {
	attempts, err := m.config.Objects.List(ctx, name.attemptsPrefix())
	if err != nil {
		return fmt.Errorf("hakoniwa: list attempts: %w", err)
	}
	for _, object := range attempts {
		if err := m.config.Objects.Delete(ctx, object.Key); err != nil {
			return fmt.Errorf("hakoniwa: delete attempt: %w", err)
		}
	}
	if err := m.config.Objects.Delete(ctx, name.pendingKey()); err != nil {
		return fmt.Errorf("hakoniwa: delete pending sweep: %w", err)
	}
	return nil
}

// recordFailure counts a failure. The directory is given up after too many, and at
// once if it is too large, as that does not change.
func (m *Manager) recordFailure(ctx context.Context, w *sweep, cause error) error {
	attributes := []any{"session_key", w.name.key, "incarnation", w.name.incarnation, "attempt", w.attempts + 1, "error", cause}
	attempt := sweepAttempt{Format: attemptFormat, Error: cause.Error(), CreatedAt: m.config.Now().UTC()}
	key := w.name.attemptsPrefix() + newID("attempt-") + documentSuffix
	if errors.Is(cause, ErrQuotaExceeded) || w.attempts+1 >= m.config.Shared.MaxAttempts {
		slog.Error("shared directory is given up: it needs attention", attributes...)
		key = w.name.deadLetterKey()
	} else {
		slog.Warn("sweep shared directory", attributes...)
	}
	_, err := m.createRecord(ctx, key, attempt)
	return err
}

// collectSnapshots deletes snapshots that are old enough, and archives that were
// never committed. The metadata goes first: an archive without it is known to be
// garbage, but not the other way round. Which of several archives the metadata
// means does not matter: they all stay as long as it does. It only needs the
// ObjectStore, so that it also works without Shared.
func (m *Manager) collectSnapshots(ctx context.Context) error {
	objects, err := m.config.Objects.List(ctx, snapshotPrefix)
	if err != nil {
		return fmt.Errorf("hakoniwa: list snapshots: %w", err)
	}
	now := m.config.Now()
	olderThan := func(object ObjectInfo, age time.Duration) bool { return now.Sub(object.LastModified) > age }
	// What is left of each snapshot once expired metadata is deleted.
	kept := map[string]bool{}
	var errs []error
	remove := func(object ObjectInfo) bool {
		if ctx.Err() != nil {
			return false
		}
		if err := m.config.Objects.Delete(ctx, object.Key); err != nil {
			errs = append(errs, fmt.Errorf("hakoniwa: delete snapshot: %w", err))
			return false
		}
		return true
	}
	for _, object := range objects {
		if name, ok := strings.CutSuffix(object.Key, documentSuffix); ok && (!olderThan(object, m.config.SnapshotRetention) || !remove(object)) {
			kept[name] = true
		}
	}
	for _, object := range objects {
		if strings.HasSuffix(object.Key, archiveSuffix) && olderThan(object, archiveGrace) && !kept[snapshotOf(object.Key)] {
			remove(object)
		}
	}
	return errors.Join(append(errs, ctx.Err())...)
}

// sharedSweepTimeout limits the work on one directory.
const sharedSweepTimeout = 30 * time.Minute
