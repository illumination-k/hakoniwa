package hakoniwa

import (
	"context"
	"time"
)

// Sweep and Collect are single rounds of what Run repeats.
func (m *Manager) Sweep(ctx context.Context) { m.sweep(ctx) }

func (m *Manager) Collect(ctx context.Context) { m.collect(ctx) }

func (m *Manager) SweepShared(ctx context.Context) { m.sweepShared(ctx) }

// SetTakeoverTimeout must be called before the Manager is used.
func (m *Manager) SetTakeoverTimeout(d time.Duration) { m.takeoverTimeout = d }
