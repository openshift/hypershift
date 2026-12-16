// Package ignitionpayload is the generator side of the split ignition system. For each
// IgnitionPayload CR it reads the config the CR names, renders the payload, stores it in the
// PayloadStore keyed by (CR, rolloutGeneration), authors the pointer-ignition userData Secret a
// node boots with, and advances status to drive rollouts. The consumer (for NodePools,
// nodepool/ignitionconsumer) owns the CR's spec; the generator owns its status.
//
// # Two hashes
//
// The payload-identity hash (status.current.configHash) covers everything embedded in the rendered
// bytes. When it changes, the current generation is re-rendered in place. The rollout hash covers
// only what should roll nodes. When it changes, a new rolloutGeneration is committed. See hash.go.
//
// # Invariants
//
// The code relies on these, and comments elsewhere refer to them by name.
//
// Committed-status reads. Reconcile reads the CR uncached, and every write through commitStatus
// re-reads it uncached, so no decision (the next rolloutGeneration, which generations to free) is
// made on an informer that has not yet seen this controller's last commit. Watch streams for
// different kinds are not ordered, so two more inputs are read uncached:
//
//   - the rollout ConfigMaps, which feed the rollout hash: a cached read could pair the CR's new
//     spec with stale contents and commit a rollout of that mix, followed by a second rollout once
//     the cache catches up.
//   - the HostedControlPlane, whose configuration hash gates the render on the CPO's
//     machine-config-server ConfigMap: a consumer publishes a global-config rollout signal only
//     once the HostedControlPlane carries that configuration, so an uncached read gates the render
//     on a configuration at least as new as the signal.
//
// Guarded commits. A status mutation through commitStatus applies only against the status.current
// generation the reconcile decided on (committedGen). If another writer, such as an overlapping
// leader, has moved it, the commit aborts and the next reconcile decides again. A generation number
// is therefore never bound to two rollouts. The one status write outside commitStatus is
// recordGenerationFailure, which sets only the PayloadGenerated=False condition with an
// optimistic-lock patch and a cached re-read. It never changes status.current or the retention
// floor. A stale failure written by an overlapping leader is corrected by the next reconcile; until
// then the consumer may treat that spec generation as processed, and its next write pass is still
// made under a pause.
//
// Prepare, then commit. A new generation's payload and userData Secret are written before status
// names it, and a generation is freed only after committed status has stopped naming it (it is
// below status.oldestRetainedRolloutGeneration). Status never names a generation whose payload or
// Secret is missing.
//
// Tokens never wait. Token renewal needs no inputs and runs on every reconcile, whatever else
// fails, and a reconcile with a generation requeues within half the token TTL. A missing input, an
// invalid config, or a long pause never lets a bootstrap token expire.
//
// Pause. While spec.reconciliation is RolloutsPaused the consumer is mid-write, so the inputs may be
// a partial set. Inputs whose rollout hash differs from status.current's are neither rolled out,
// recorded as a baseline, nor rendered into the current generation. A rollout or rebaseline commit
// whose re-read finds the CR paused, or at a different spec generation than the one hashed, aborts;
// the consumer's writes are spec changes, which trigger the reconcile that acts on the complete
// inputs.
//
// Observed generation. Every PayloadGenerated result, success or failure, records the spec
// generation it was computed for, so a consumer that waits for observedGeneration ==
// metadata.generation can always write the spec that fixes a failure.
package ignitionpayload
