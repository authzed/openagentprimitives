//go:build !unix

package diskimage

// Native cloning is unsupported here; no clone-success path is used.
const cloneNoFollow = 0
