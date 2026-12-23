// Package ignitionconsumer is the NodePool controller's side of the split ignition system. For each
// NodePool it authors an IgnitionPayload CR in the hosted control plane namespace, copies the
// NodePool's config sources into CR-owned ConfigMaps for the generator, and returns the no-roll
// adoption decision: which userData Secret the NodePool's machines point at, and the InPlace config
// version to stamp.
//
// # Consumer contract
//
// The code relies on these, and comments elsewhere refer to them by name.
//
// Own inputs. Every rollout manifest lives in a CR-owned ConfigMap the consumer writes: user config
// copies, the core MachineConfigs it renders itself, and NTO output copies. The other rollout inputs
// are spec fields the consumer also writes: the release image, the pull-secret and trust-bundle
// names, the OS image stream, and additionalRolloutInputs (for example the API endpoint identity,
// which rolls nodes even though the HAProxy config is a management input). Only the consumer's own
// writes change the rollout hash, so a control-plane upgrade alone never rolls a pool. The consumer
// never parses a ConfigMap's contents.
//
// Write gate. New rollout inputs are written only once the generator has processed the latest spec:
// PayloadGenerated.observedGeneration == metadata.generation, whatever its status, so a failing spec
// can still be fixed.
//
// Write pass. A write pass sets spec.reconciliation to RolloutsPaused, writes every rollout
// ConfigMap, then writes the spec, the NTO adoption state, and reconciliation=Active in one Update.
// The generator never commits a rollout while paused, so one pass yields at most one new
// generation, however many ConfigMaps it changes. A paused CR is an interrupted pass and is always
// completed first. Management-only inputs (the HAProxy config) are written outside the pause,
// because they only refresh the current payload.
//
// Supersede. A pending change is written before the machines are pointed at a new generation, so
// if the inputs change again while a pass is being rendered (for example, a user corrects a mistaken
// edit), the pool rolls once, straight to the latest inputs. The skipped generation stays retained
// until the floor passes it, so the pool can lag status.current by more than one generation, bounded
// by the generator's retention cap.
//
// Immutable NTO copies. An NTO copy's name carries a digest of its data, and copies are created
// immutable, so a copy that exists under a name always holds that content. The NTO copy names the
// spec references fully identify the NTO output the pool uses.
package ignitionconsumer
