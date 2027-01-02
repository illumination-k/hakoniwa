package hakoniwa

import (
	"context"
	"errors"
	"fmt"
)

// contents is what operations work with. What the fields refer to is never
// modified, only replaced, so a copy is a consistent snapshot.
type contents struct {
	rec       *SessionRecord // nil if the session does not exist
	manifests []*Manifest    // ascending
	sandbox   *SandboxRef    // the one of rec.EpochActive, if active
	// dirty tells whether losing the sandbox may lose changes, as far as that is
	// known without asking it. Only the sandbox knows whether there are any, so a
	// checkpoint does not rely on this.
	dirty bool
	// baseCorrupt tells that the head shares chunks with a generation that could
	// not be restored. The next checkpoint must not take over any. It implies dirty.
	baseCorrupt bool
}

func (c contents) gens() []int64 {
	gens := make([]int64, len(c.manifests))
	for i, m := range c.manifests {
		gens[i] = m.Gen
	}
	return gens
}

func (c contents) head() int64 { return c.rec.HeadBase.Head(c.gens()) }

func (c contents) nextGen() int64 { return c.rec.HeadBase.NextGen(c.gens()) }

// manifest returns nil if there is no such generation.
func (c contents) manifest(gen int64) *Manifest {
	for _, m := range c.manifests {
		if m.Gen == gen {
			return m
		}
	}
	return nil
}

// distrust is called when a generation turned out to be corrupt. It is not known
// which of its chunks are, but a head without any of them is not affected.
func (s *session) distrust(gen int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	corrupt, head := s.manifest(gen), s.manifest(s.head())
	if s.sandbox == nil || corrupt == nil || head == nil {
		return
	}
	headOnly := contents{manifests: []*Manifest{head}}
	for chunk := range corrupt.chunks() {
		if headOnly.uses(chunk.Path) {
			s.dirty, s.baseCorrupt = true, true
			return
		}
	}
}

func (s *session) snapshot() contents {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.contents
}

func (s *session) sync(ctx context.Context) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	if err := s.load(ctx); err != nil {
		return err
	}
	return s.settle(ctx)
}

// load reads the session unless that was done before. It requires s.writing.
func (s *session) load(ctx context.Context) error {
	if err := s.m.fenced(); err != nil || s.loaded {
		return err
	}
	rec, err := s.m.config.States.LoadState(ctx, s.name.namespace, s.name.id)
	if errors.Is(err, ErrNotFound) {
		s.loaded = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("hakoniwa: load session: %w", err)
	}
	manifests, err := s.m.config.States.ListGenerations(ctx, s.name.namespace, s.name.id)
	if err != nil {
		return fmt.Errorf("hakoniwa: load generations: %w", err)
	}
	var sandbox *SandboxRef
	var execID string
	reachable := true
	if rec.Phase == PhaseActive {
		sandboxes, err := s.sandboxes(ctx)
		if err != nil {
			return err
		}
		for _, ref := range sandboxes {
			if ref.Epoch == rec.EpochActive && !ref.Stopped {
				sandbox = ref
			}
		}
		if sandbox == nil {
			// This follows from what is stored, so there is no need to store it
			// now. The next write does.
			lost := *rec
			lost.Phase, lost.Reason = PhaseSuspended, ReasonPodLost
			lost.Clean, lost.SuspendedAt = new(false), new(s.m.config.Now().UTC())
			rec = &lost
		} else if execID, reachable, err = s.takeOver(ctx, sandbox); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// What ran in the sandbox before is not known, so assume changes.
	s.contents = contents{rec: rec, manifests: manifests, sandbox: sandbox, dirty: sandbox != nil}
	s.lastActive = s.m.config.Now()
	s.loaded = true
	switch {
	case !reachable:
		// This must be stored: the sandbox may still come back.
		s.suspend(ctx, ReasonPodLost)
	case execID != "":
		s.followExec(ctx, execID)
	}
	return nil
}

// write is a durable write. send may be called several times and must write
// the same thing each time; apply then brings the session up to date and is
// called with s.mu locked.
type write struct {
	send  func(context.Context) error
	apply func()
}

// commit does a durable write. On an error other than ErrFenced it may still
// have happened, for example if only the response was lost. It then stays
// pending, and nothing else happens to the session until it is repeated
// successfully: a new write in its place could be mistaken for that of another
// writer, and so could the lost one if it arrives late.
func (s *session) commit(ctx context.Context, prepare func(contents) (*write, error)) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	if err := s.settle(ctx); err != nil {
		return err
	}
	w, err := prepare(s.snapshot())
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.pending = w
	s.mu.Unlock()
	return s.settle(ctx)
}

// settle completes the pending write, if any. It requires s.writing.
func (s *session) settle(ctx context.Context) error {
	if err := s.m.fenced(); err != nil {
		return err
	}
	s.mu.Lock()
	w := s.pending
	s.mu.Unlock()
	if w == nil {
		return nil
	}
	err := w.send(ctx)
	if errors.Is(err, ErrConflict) {
		return s.m.fence(err)
	}
	if err != nil {
		return fmt.Errorf("hakoniwa: outcome of write is unknown: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	w.apply()
	s.pending = nil
	return nil
}

// appendState writes the next state record. update changes a copy of the
// current one and must replace maps instead of modifying them. apply may be
// nil.
func (s *session) appendState(ctx context.Context, opID string, update func(*SessionRecord) error, apply func()) error {
	return s.commit(ctx, func(current contents) (*write, error) {
		next := SessionRecord{Format: StateFormat, Namespace: s.name.namespace, SessionID: s.name.id}
		if current.rec != nil {
			next = *current.rec
		}
		next.Rev++
		next.OpID = opID
		next.Writer = s.m.config.Writer
		if err := update(&next); err != nil {
			return nil, err
		}
		return &write{
			send: func(ctx context.Context) error {
				return s.m.config.States.AppendState(ctx, s.name.namespace, s.name.id, &next)
			},
			apply: func() {
				s.rec = &next
				if apply != nil {
					apply()
				}
			},
		}, nil
	})
}
