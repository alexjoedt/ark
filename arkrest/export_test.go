package arkrest

import "time"

// SetFirstWait replaces the pause before the second attempt of a request.
func SetFirstWait(b *Backend, d time.Duration) { b.firstWait = d }

// SetWall replaces the wall clock of b.
func SetWall(b *Backend, now func() time.Time) { b.wall = now }
