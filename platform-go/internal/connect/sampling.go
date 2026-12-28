package connect

// Sampling says that Read is asked for some rows of a table only, while the source may be read
// elsewhere at the same time. A source that a system knows by one name must use another one then.
func (f *Feed) Sampling() bool { return f.sample != nil }
