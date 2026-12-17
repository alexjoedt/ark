package arkrest

import "time"

// SetFirstWait replaces the pause before the second attempt of a request.
func SetFirstWait(b *Backend, d time.Duration) { b.firstWait = d }
