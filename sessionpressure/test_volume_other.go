//go:build !darwin

package sessionpressure

// DefaultTestVolume is nil off macOS: the test TMPDIR volume is a macOS RAM
// disk.
func DefaultTestVolume() *TestVolume { return nil }
