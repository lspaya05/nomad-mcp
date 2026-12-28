package bridge

// SetTempDir lets tests see the temporary archives.
func (b *SnapshotBuilder) SetTempDir(dir string) { b.tempDir = dir }
