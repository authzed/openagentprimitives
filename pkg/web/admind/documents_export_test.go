package admind

// SetDocumentsMaxScan lowers the documents list scan bound for a test and
// returns the function that restores it.
func SetDocumentsMaxScan(n int) (restore func()) {
	old := documentsMaxScan
	documentsMaxScan = n
	return func() { documentsMaxScan = old }
}
