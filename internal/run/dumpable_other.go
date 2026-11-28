//go:build !linux

package run

// HardenProcess is a no-op outside Linux; there the token must come from an isolated job
// (ws loop --export + ws publish) rather than from the evaluating process.
func HardenProcess() {}
