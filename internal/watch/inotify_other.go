//go:build !linux

package watch

// newInotify returns errUnsupported: there is no inotify outside Linux.
func newInotify() (notifier, error) {
	return nil, errUnsupported
}

// watchLimit returns the limit of the inotify watches: none here.
func watchLimit() string {
	return "unknown"
}
