//go:build !darwin && !linux

package procreap

// emptyLister finds no processes, which makes Reap a no-op on platforms
// without an enumeration.
type emptyLister struct{}

func newLister() Lister { return emptyLister{} }

func (emptyLister) List() ([]Proc, error) { return nil, nil }
