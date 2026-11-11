//go:build !darwin && !linux && !windows

package awake

type system struct{}

func (system) Hold(string) (Held, error) { return Held{}, ErrUnsupported }
