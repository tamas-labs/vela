package service

// SetFreeSpace makes the services of o read the free space with f, in place
// of statfs, for the tests of the free space guard.
func SetFreeSpace(o *Options, f func(dir string) (Space, error)) {
	o.freeSpace = f
}
