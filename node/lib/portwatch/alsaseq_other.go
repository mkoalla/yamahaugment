//go:build !(cgo && linux)

package portwatch

func Probe(a *Addr, out bool) (Status, error) { return Status{}, ErrProbeUnsupported }
