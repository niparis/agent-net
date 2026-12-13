package daemon

// writeOrder keeps slow writes in the order they were decided, with no lock
// held while one runs: whoever waits for the guarding lock never waits for the
// disk (B12). The order matters because an older row written late would replace
// a newer one, and could mark an ended worker as running again.
type writeOrder struct{ last chan struct{} }

// next takes the next place in the order. The caller holds the lock that guards
// o. It must release that lock and then run the result, or every later write
// waits for ever.
func (o *writeOrder) next(write func()) (run func()) {
	before, done := o.last, make(chan struct{})
	o.last = done
	return func() {
		defer close(done)
		if before != nil {
			<-before
		}
		write()
	}
}
