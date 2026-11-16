//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// m.Run returns only after testing's cleanup callbacks. A clean VM shutdown is
// therefore never substituted for the overall assertion/cleanup test result.
func TestMain(m *testing.M) {
	directory := os.Getenv("OAP_ACCEPTANCE_TEST_REPORT")
	if directory == "" {
		os.Exit(m.Run())
	}
	code, err := runWithTestReport(directory, m.Run)
	if err != nil {
		fmt.Fprintln(os.Stderr, "acceptance test reporting failed; preserve report directory")
		code = 1
	}
	os.Exit(code)
}

func runWithTestReport(directory string, run func() int) (int, error) {
	canonical, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return 1, err
	}
	st, err := os.Stat(directory)
	if err != nil {
		return 1, err
	}
	if canonical != directory || !st.IsDir() || st.Mode().Perm() != 0700 {
		return 1, fmt.Errorf("report directory must be canonical and private")
	}
	logfile, err := os.OpenFile(filepath.Join(directory, "test-output.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 1, err
	}
	defer logfile.Close()
	r, w, err := os.Pipe()
	if err != nil {
		return 1, err
	}
	savedOut, savedErr := os.Stdout, os.Stderr
	fmt.Fprintln(savedOut, "bounded test evidence:", directory)
	os.Stdout, os.Stderr = w, w
	writer := newDiagnosticWriter(logfile, 1<<20)
	drained := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(writer, r)
		if copyErr != nil {
			_, _ = io.Copy(io.Discard, r)
		}
		closeErr := writer.Close()
		r.Close()
		if copyErr != nil {
			drained <- copyErr
		} else {
			drained <- closeErr
		}
	}()
	code := run()
	os.Stdout, os.Stderr = savedOut, savedErr
	pipeErr := w.Close()
	drainErr := <-drained
	syncErr := logfile.Sync()
	logCloseErr := logfile.Close()
	if pipeErr != nil || drainErr != nil || syncErr != nil || logCloseErr != nil {
		code = 1
	}
	result := struct {
		ExitCode          int
		CleanupFinished   bool
		FinishedAt        string
		LogWriteSucceeded bool
		LogTruncated      bool
	}{code, true, time.Now().UTC().Format(time.RFC3339Nano), pipeErr == nil && drainErr == nil && syncErr == nil && logCloseErr == nil, writer.truncated}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return 1, err
	}
	file, err := os.CreateTemp(directory, ".result-")
	if err != nil {
		return 1, err
	}
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return 1, err
	}
	if err = os.Rename(file.Name(), filepath.Join(directory, "test-result.json")); err != nil {
		return 1, err
	}
	dir, err := os.Open(directory)
	if err != nil {
		return 1, err
	}
	err = dir.Sync()
	closeErr = dir.Close()
	if err == nil {
		err = closeErr
	}
	fmt.Fprintf(savedOut, "acceptance test exit=%d; evidence=%s\n", code, directory)
	return code, err
}
