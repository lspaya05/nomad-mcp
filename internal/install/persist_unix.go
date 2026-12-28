//go:build !windows

package install

// persist runs op. Only Windows fails a read or a rename because of another at
// the same moment.
func persist(op func() error) error { return op() }
