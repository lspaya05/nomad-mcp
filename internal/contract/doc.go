// Package contract holds what the bridge, hub and runner must agree on: wire
// types, run states, limits, validation, HTTP routes and reply rendering.
//
// It performs no I/O and imports only the standard library.
//
// A spawn run uses the same states as a test run. "running" means its
// reservation is held, and Step says how far the launch has come:
//
//	pending -> dispatching -> queued -> running --------------+-> passed   (worker reported done)
//	                            |          |                 +-> failed   (worker reported failed)
//	                            |          |                 +-> infra_error (no claim, mismatch,
//	                            |          |                 |     terminal gone without a report)
//	                            +----------+-> canceling ----+-> canceled (no terminal runs)
//
//	step, while running or canceling:
//	"" -> claimed -> creating -> created -> sending -> sent
//
// Before creating, a cancel or a lost reservation ends the run by itself. From
// creating on, only the holder of the claim, after it verified the terminal, or
// the hub's operator ends it. A Pane that fails its checks moves the run to
// canceling and, once its terminal is verified gone, to infra_error. A missed heartbeat freezes the run: it keeps its
// state and step until a bridge of the same identity takes the claim over.
package contract
