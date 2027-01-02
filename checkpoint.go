package hakoniwa

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"unicode/utf8"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// CheckpointRequest describes a checkpoint.
type CheckpointRequest struct {
	// Label is optional and has at most 64 characters. Labeled generations are
	// the last ones to be deleted when there are too many.
	Label string
}

// CheckpointResult tells which generation holds the workspace.
type CheckpointResult struct {
	Gen int64
	// Unchanged means that Gen already existed.
	Unchanged bool
	// Evicted are the generations that were deleted to stay within Limits.
	Evicted []int64
}

// Checkpoint saves the workspace as a new generation, unless nothing was written
// since the head. It only stores what changed. Generation 0 is the empty
// workspace.
func (m *Manager) Checkpoint(ctx context.Context, namespace, id string, req CheckpointRequest) (*CheckpointResult, error) {
	kind, label := KindAuto, (*string)(nil)
	if req.Label != "" {
		if !utf8.ValidString(req.Label) || utf8.RuneCountInString(req.Label) > maxLabelLength {
			return nil, fmt.Errorf("%w: label", ErrInvalidArgument)
		}
		kind, label = KindManual, &req.Label
	}
	s, err := m.acquire(namespace, id)
	if err != nil {
		return nil, err
	}
	defer m.release(s)
	if err = s.lock(ctx); err != nil {
		return nil, err
	}
	err = s.ready()
	if err == nil {
		err = s.idle()
	}
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	op := s.start(ctx, OpCheckpoint, "", m.config.Limits.CheckpointTimeout, func(ctx context.Context, opID string) (any, error) {
		return s.checkpoint(ctx, opID, kind, label, 0)
	})
	s.mu.Unlock()
	return wait[*CheckpointResult](ctx, op)
}

// checkpoint is the operation itself, also used by Restore, which will need
// generation keep: that one is not evicted. 0 is none.
func (s *session) checkpoint(ctx context.Context, opID string, kind GenerationKind, label *string, keep int64) (*CheckpointResult, error) {
	result, err := s.saveWorkspace(ctx, opID, kind, label)
	s.mu.Lock()
	s.lastCheckpointErr = err
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !result.Unchanged {
		result.Evicted = s.evict(ctx, keep)
	}
	return result, nil
}

func (s *session) saveWorkspace(ctx context.Context, opID string, kind GenerationKind, label *string) (*CheckpointResult, error) {
	config := &s.m.config
	now := s.snapshot()
	// The number is reserved by being the current operation. Nothing durable
	// is needed: the manifest is what claims it.
	head, gen := now.head(), now.nextGen()
	unchanged := &CheckpointResult{Gen: head, Unchanged: true}
	if !now.dirty {
		return unchanged, nil
	}
	agent, err := s.agent(now.sandbox)
	if err != nil {
		return nil, err
	}
	var base []Layer
	request := agentapi.PrepareRequest{
		OpID:     opID,
		MaxBytes: config.Limits.WorkspaceBytes,
		MaxFiles: config.Limits.WorkspaceFiles,
	}
	if now.baseCorrupt {
		// The agent knows no workspace of this operation, so it archives everything.
		request.HeadOpID = opID
	} else if m := now.manifest(head); m != nil {
		base, request.HeadOpID = m.Layers, m.OpID
	}
	prepared, err := agent.PrepareCheckpoint(ctx, request)
	if err != nil {
		return nil, agentError(err)
	}
	if prepared.Unchanged {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.dirty = false
		return unchanged, nil
	}
	finish := func() {
		// The agent would also drop the archive when the next operation starts.
		if finishErr := agent.FinishCheckpoint(ctx, opID); finishErr != nil {
			slog.Warn("discard local archive", "session_key", s.key, "error", finishErr)
		}
	}
	manifest := &Manifest{
		Format:      ManifestFormat,
		Namespace:   s.name.namespace,
		SessionID:   s.name.id,
		Incarnation: now.rec.Incarnation,
		Gen:         gen,
		ParentGen:   head,
		Epoch:       now.rec.EpochActive,
		OpID:        opID,
		Kind:        kind,
		Label:       label,
		Content:     ManifestContent(prepared.Content),
		CreatedAt:   s.m.config.Now().UTC(),
	}
	// The agent is not trusted. What it says must not reach the commit, which
	// would be repeated for good.
	added, err := manifest.stack(base, prepared)
	if err == nil {
		err = manifest.Validate()
	}
	if err != nil {
		finish()
		return nil, fmt.Errorf("hakoniwa: agent described its archive wrongly: %w", err)
	}
	// The head is never evicted, so it has to fit by itself.
	if size, limit := manifest.Bytes(), config.Limits.GenerationBytes; size > limit {
		finish()
		return nil, fmt.Errorf("%w: the generation has %d bytes, the limit is %d", ErrQuotaExceeded, size, limit)
	}
	err = s.upload(ctx, agent, opID, added)
	finish()
	if err != nil {
		return nil, err
	}
	if err = s.verifyUpload(ctx, added); err != nil {
		return nil, err
	}
	// This is the commit. It also moves the head, which follows from the
	// manifests that exist, so no state record is needed.
	err = s.commit(ctx, func(contents) (*write, error) {
		return &write{
			send: func(ctx context.Context) error {
				return config.States.CommitGeneration(ctx, s.name.namespace, s.name.id, manifest)
			},
			apply: func() {
				s.manifests = append(slices.Clip(s.manifests), manifest)
				s.dirty, s.baseCorrupt = false, false
			},
		}, nil
	})
	if err != nil {
		return nil, err
	}
	return &CheckpointResult{Gen: gen}, nil
}

// stack sets the layers: those of base that the agent keeps, with the new one on
// top, which it returns.
func (m *Manifest) stack(base []Layer, prepared *agentapi.PrepareResponse) (added Layer, err error) {
	if prepared.Keep < 0 || prepared.Keep > len(base) {
		return Layer{}, fmt.Errorf("it keeps %d of %d layers", prepared.Keep, len(base))
	}
	if len(prepared.Chunks) > maxChunks {
		return Layer{}, fmt.Errorf("there are %d chunks", len(prepared.Chunks))
	}
	for i, chunk := range prepared.Chunks {
		added.Chunks = append(added.Chunks, Chunk{Path: ChunkPath(m.Gen, m.OpID, i), SHA256: chunk.SHA256, Bytes: chunk.Bytes})
	}
	m.Layers = append(slices.Clone(base[:prepared.Keep]), added)
	return added, nil
}

// upload makes the agent upload a layer. What the agent says about it is not
// trusted, but all it can do with the requests is store that very content.
func (s *session) upload(ctx context.Context, agent *agentapi.Client, opID string, layer Layer) error {
	config := &s.m.config
	uploads := make([]agentapi.Upload, 0, len(layer.Chunks))
	for _, chunk := range layer.Chunks {
		sum, err := hex.DecodeString(chunk.SHA256)
		if err != nil {
			return fmt.Errorf("hakoniwa: decode SHA-256: %w", err)
		}
		presigned, err := config.Objects.PresignPut(ctx, s.objectKey(chunk.Path), sum, chunk.Bytes, config.Limits.CheckpointTimeout+presignMargin)
		if err != nil {
			return fmt.Errorf("hakoniwa: presign upload: %w", err)
		}
		uploads = append(uploads, agentapi.Upload{URL: presigned.URL, Headers: presigned.SignedHeaders})
	}
	if err := agent.CommitUpload(ctx, opID, agentapi.UploadRequest{Chunks: uploads}); err != nil {
		return agentError(err)
	}
	return nil
}

func (s *session) verifyUpload(ctx context.Context, layer Layer) error {
	for _, chunk := range layer.Chunks {
		info, err := s.m.config.Objects.Head(ctx, s.objectKey(chunk.Path))
		if err != nil {
			return fmt.Errorf("hakoniwa: verify upload: %w", err)
		}
		if info.Size != chunk.Bytes {
			return fmt.Errorf("hakoniwa: verify upload: stored %d bytes instead of %d", info.Size, chunk.Bytes)
		}
		// Not every store has a checksum to compare with.
		if info.SHA256 != nil && hex.EncodeToString(info.SHA256) != chunk.SHA256 {
			return errors.New("hakoniwa: verify upload: stored content has a different SHA-256")
		}
	}
	return nil
}

// evict deletes generations until the session is within its limits, but not
// the head or keep. A failure is not one of the checkpoint, which is
// committed: whatever remains is up to the next one.
func (s *session) evict(ctx context.Context, keep int64) []int64 {
	var evicted []int64
	for _, m := range s.evictable(keep) {
		if err := s.deleteGeneration(ctx, m); err != nil {
			slog.Warn("evict generation", "session_key", s.key, "gen", m.Gen, "error", err)
			break
		}
		evicted = append(evicted, m.Gen)
	}
	return evicted
}

// evictable returns what has to go, in order. If that is only because of the size,
// generations stay as long as deleting them would not free anything.
func (s *session) evictable(keep int64) []*Manifest {
	now := s.snapshot()
	limits := s.m.config.Limits
	count, size := len(now.manifests), int64(0)
	users := map[string]int{} // how many generations have the chunk of that path
	for _, m := range now.manifests {
		for chunk := range m.chunks() {
			if users[chunk.Path]++; users[chunk.Path] == 1 {
				size += chunk.Bytes
			}
		}
	}
	order := []GenerationKind{KindAuto, KindPreRestore, KindManual}
	candidates := slices.DeleteFunc(slices.Clone(now.manifests), func(m *Manifest) bool {
		return m.Gen == now.head() || m.Gen == keep
	})
	slices.SortStableFunc(candidates, func(a, b *Manifest) int {
		return slices.Index(order, a.Kind) - slices.Index(order, b.Kind)
	})
	frees := func(m *Manifest) bool {
		for chunk := range m.chunks() {
			if users[chunk.Path] < 2 {
				return true
			}
		}
		return false
	}
	var victims []*Manifest
	for count > limits.Generations || size > limits.GenerationBytes {
		// From the start each time: the last victim may have been the only other one
		// with some chunk.
		next := slices.IndexFunc(candidates, func(m *Manifest) bool { return count > limits.Generations || frees(m) })
		if next < 0 {
			break
		}
		m := candidates[next]
		candidates = slices.Delete(candidates, next, next+1)
		victims = append(victims, m)
		count--
		for chunk := range m.chunks() {
			if users[chunk.Path]--; users[chunk.Path] == 0 {
				size -= chunk.Bytes
			}
		}
	}
	return victims
}

// deleteGeneration deletes the manifest first, so that there is never a
// generation without its chunks. Those that other generations have stay. That
// cannot change meanwhile: a new generation only takes over chunks of the head,
// which is never deleted.
func (s *session) deleteGeneration(ctx context.Context, m *Manifest) error {
	if err := s.m.fenced(); err != nil {
		return err
	}
	if err := s.m.config.States.DeleteGeneration(ctx, s.name.namespace, s.name.id, m.Gen); err != nil {
		return err
	}
	s.mu.Lock()
	s.manifests = slices.DeleteFunc(slices.Clone(s.manifests), func(other *Manifest) bool { return other.Gen == m.Gen })
	s.mu.Unlock()
	remaining := s.snapshot()
	for chunk := range m.chunks() {
		if remaining.uses(chunk.Path) {
			continue
		}
		if err := s.m.config.Objects.Delete(ctx, s.objectKey(chunk.Path)); err != nil {
			// The generation is gone all the same. A chunk without a manifest is
			// garbage that the sweeper collects.
			slog.Warn("delete chunk", "session_key", s.key, "gen", m.Gen, "error", err)
		}
	}
	return nil
}

// ListGenerations returns the generations, newest first. Those of a destroyed
// session are included as long as they are retained.
func (m *Manager) ListGenerations(ctx context.Context, namespace, id string) ([]Manifest, error) {
	s, err := m.acquire(namespace, id)
	if err != nil {
		return nil, err
	}
	defer m.release(s)
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()
	if err := s.exists(); err != nil && !errors.Is(err, ErrSessionDestroyed) {
		return nil, err
	}
	generations := make([]Manifest, 0, len(s.manifests))
	for _, manifest := range slices.Backward(s.manifests) {
		generations = append(generations, *manifest)
	}
	return generations, nil
}
