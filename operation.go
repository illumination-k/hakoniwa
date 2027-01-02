package hakoniwa

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// OperationType names an operation.
type OperationType string

// Operation types.
const (
	OpEnsure     OperationType = "ensure"
	OpExec       OperationType = "exec"
	OpCheckpoint OperationType = "checkpoint"
	OpRestore    OperationType = "restore"
	OpDestroy    OperationType = "destroy"
	// OpSuspend is started by the Manager itself.
	OpSuspend OperationType = "suspend"
)

// OperationStatus is the progress of an operation.
type OperationStatus string

// Operation statuses.
const (
	OpRunning   OperationStatus = "running"
	OpSucceeded OperationStatus = "succeeded"
	OpFailed    OperationStatus = "failed"
)

// Operation describes an operation on a session.
type Operation struct {
	ID     string
	Type   OperationType
	Status OperationStatus
	// Err is set for failed operations.
	Err error
}

// operation is an operation in progress. A session has at most one, which is
// what serializes them.
type operation struct {
	id     string
	typ    OperationType
	target string // tells whether another call wants the same thing
	cancel context.CancelCauseFunc

	done   chan struct{} // closed once the fields below are final
	result any
	err    error
}

// wait returns the result of an operation, or an error once ctx is canceled.
// The operation itself goes on in that case.
func wait[T any](ctx context.Context, op *operation) (T, error) {
	var none T
	select {
	case <-op.done:
	case <-ctx.Done():
		return none, ctx.Err()
	}
	if op.err != nil {
		return none, op.err
	}
	result, ok := op.result.(T)
	if !ok {
		return none, fmt.Errorf("hakoniwa: operation %s returned %T", op.typ, op.result)
	}
	return result, nil
}

// start begins an operation. It requires s.mu and that there is none. f must
// not assume that the context it gets has the deadline of ctx.
func (s *session) start(ctx context.Context, typ OperationType, target string, timeout time.Duration, f func(ctx context.Context, opID string) (any, error)) *operation {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	op := &operation{id: newID(opIDPrefix), typ: typ, target: target, cancel: cancel, done: make(chan struct{})}
	s.op = op
	s.refs.Add(1)
	go func() {
		defer s.m.release(s)
		defer cancel(nil)
		defer context.AfterFunc(s.m.running, func() { cancel(s.m.fenced()) })()
		timeoutCtx, cancelTimeout := context.WithTimeout(ctx, timeout)
		defer cancelTimeout()
		result, err := f(timeoutCtx, op.id)
		if cause := context.Cause(timeoutCtx); err != nil && cause != nil && !errors.Is(err, cause) {
			err = fmt.Errorf("%w: %w", cause, err)
		}
		s.end(op, result, err)
	}()
	return op
}

func (s *session) end(op *operation, result any, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op.result, op.err = result, err
	s.op = nil
	s.lastOp = &Operation{ID: op.id, Type: op.typ, Status: OpSucceeded}
	if err != nil {
		s.lastOp.Status, s.lastOp.Err = OpFailed, err
	}
	if op.typ != OpSuspend {
		s.lastActive = s.m.config.Now()
	} else if err != nil {
		s.suspendRetry = s.m.config.Now().Add(suspendRetryInterval)
	}
	close(op.done)
}
