// Package hakoniwa is the core of Hakoniwa, a simple sandbox for AI agents:
// ephemeral sandboxes whose filesystem is checkpointed into generations on
// object storage at turn boundaries.
//
// Sessions are owned by the caller; Hakoniwa only maps an external session ID
// to a sandbox and its generations. What varies between deployments is behind
// three interfaces: [StateStore], [ObjectStore] and [Runtime]. This package
// depends on the standard library only; SDK-backed implementations live in
// their own packages (objectstore/..., statestore/..., runtime/...).
package hakoniwa
