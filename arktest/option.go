package arktest

// Option changes how a Run function runs its suite. No option exists yet; the
// parameter is there so one can be added without breaking a caller.
type Option func(*options)

type options struct{}

func apply(opts []Option) {
	var o options
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		opt(&o)
	}
}
