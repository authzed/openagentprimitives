//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"

	native "github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
	"github.com/stretchr/testify/require"
)

type lifecycleRecorder struct {
	errors  []string
	cleanup []func()
}

func (*lifecycleRecorder) Helper()          {}
func (r *lifecycleRecorder) Error(v ...any) { r.errors = append(r.errors, fmt.Sprint(v...)) }
func (r *lifecycleRecorder) Errorf(f string, v ...any) {
	r.errors = append(r.errors, fmt.Sprintf(f, v...))
}
func (r *lifecycleRecorder) Cleanup(f func()) { r.cleanup = append(r.cleanup, f) }
func (r *lifecycleRecorder) finish() {
	for i := len(r.cleanup) - 1; i >= 0; i-- {
		r.cleanup[i]()
	}
}

func lifecycleFixture(t *testing.T) *nativeHarness {
	t.Helper()
	root := t.TempDir()
	f, err := os.Create(filepath.Join(root, "output"))
	require.NoError(t, err)
	h := &nativeHarness{root: root, done: make(chan error, 1), output: &boundedOutput{file: f}}
	h.report.Desktop = native.ProcessIdentity{PID: 123, Version: 7, Unique: 81, StartSeconds: 100, StartMicros: 1, Boot: "fixture-boot", Executable: "/fixture/desktop"}
	h.report.ControlVM = native.ProcessIdentity{PID: 456, Version: 8, Unique: 82, StartSeconds: 101, StartMicros: 2, Boot: "fixture-boot", Executable: "/fixture/physical"}
	h.process.absent = func(native.ProcessIdentity) (bool, error) { return true, nil }
	h.record = h.persist
	return h
}

func TestLifecycleNonzeroDesktopExitFailsEvenWithIdentitiesAbsent(t *testing.T) {
	h := lifecycleFixture(t)
	h.done <- errors.New("desktop cleanup failed")
	r := &lifecycleRecorder{}
	h.shutdown(r)
	require.True(t, h.report.PhysicalAbsent)
	require.Equal(t, "desktop cleanup failed", h.report.DesktopExitError)
	require.Empty(t, h.report.ShutdownError)
	data, err := os.ReadFile(filepath.Join(h.root, "run.json"))
	require.NoError(t, err)
	require.Contains(t, string(data), `"DesktopExitError": "desktop cleanup failed"`)
	require.Contains(t, string(data), `"ShutdownError": ""`)
	require.NotEmpty(t, r.errors, "nonzero Desktop exit must fail startup acceptance even after confirmed absence")
}

func TestLifecyclePostLaunchFailuresRetainOwnedCleanup(t *testing.T) {
	for _, failure := range []string{"executable", "persistence"} {
		t.Run(failure, func(t *testing.T) {
			h := lifecycleFixture(t)
			owned := h.report.Desktop
			h.report.Desktop = native.ProcessIdentity{}
			exited := make(chan struct{})
			h.process.observe = func(int) (native.ProcessIdentity, error) { return owned, nil }
			h.process.signal = func(id native.ProcessIdentity, sig syscall.Signal) error {
				require.Equal(t, owned, id)
				require.Equal(t, syscall.SIGINT, sig)
				close(exited)
				return nil
			}
			binary := owned.Executable
			if failure == "executable" {
				binary = "/fixture/other"
			} else {
				h.record = func() error { return errors.New("injected persistence failure") }
			}
			r := &lifecycleRecorder{}
			err := h.trackDesktop(r, binary, 123, func() error { <-exited; return nil })
			require.Error(t, err)
			require.Len(t, r.cleanup, 1, "every successful Start must register bounded cleanup before validation or persistence")
			r.finish()
			select {
			case <-exited:
			default:
				t.Fatal("owned launched process escaped cleanup")
			}
			require.True(t, h.report.PhysicalAbsent)
		})
	}
}

func TestLifecycleUnknownBirthRetainsUncertaintyWithoutSignal(t *testing.T) {
	h := lifecycleFixture(t)
	h.report.Desktop = native.ProcessIdentity{}
	h.report.ControlVM = native.ProcessIdentity{}
	h.process.observe = func(int) (native.ProcessIdentity, error) {
		return native.ProcessIdentity{}, errors.New("birth lookup unavailable")
	}
	h.process.signal = func(native.ProcessIdentity, syscall.Signal) error {
		t.Fatal("unknown birth must never be signaled")
		return nil
	}
	h.process.absent = func(native.ProcessIdentity) (bool, error) {
		t.Fatal("unknown birth cannot establish absence")
		return false, nil
	}
	released := make(chan struct{})
	defer close(released)
	r := &lifecycleRecorder{}
	err := h.trackDesktop(r, "/fixture/desktop", 123, func() error { <-released; return nil })
	require.ErrorContains(t, err, "birth lookup unavailable")
	require.Len(t, r.cleanup, 1)
	r.finish()
	require.Equal(t, 123, h.report.DesktopLaunchPID)
	require.NotEmpty(t, h.report.DesktopLaunchedAt)
	require.Zero(t, h.report.Desktop.PID)
	require.Contains(t, h.report.ShutdownError, "birth was never established")
	require.NotEmpty(t, r.errors)
	data, err := os.ReadFile(filepath.Join(h.root, "run.json"))
	require.NoError(t, err)
	require.Contains(t, string(data), `"DesktopLaunchPID": 123`)
	require.Contains(t, string(data), "birth lookup unavailable")
}

// synctest.Wait reaches a deterministic quiescent point while observation is
// blocked. A pre-observation Wait/reap must have run by then, without sleeps.
func TestLifecycleDoesNotReapUntilBirthObservationFinishes(t *testing.T) {
	for _, observationFails := range []bool{false, true} {
		name := "success"
		if observationFails {
			name = "observation_failure"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := lifecycleFixture(t)
				owned := h.report.Desktop
				h.report.Desktop = native.ProcessIdentity{}
				observing := make(chan struct{})
				release := make(chan struct{})
				waited := make(chan struct{})
				finished := make(chan error, 1)
				h.process.observe = func(int) (native.ProcessIdentity, error) {
					close(observing)
					<-release
					if observationFails {
						return native.ProcessIdentity{}, errors.New("observation failed")
					}
					return owned, nil
				}
				h.process.signal = func(native.ProcessIdentity, syscall.Signal) error {
					t.Error("already waited process must not be signaled")
					return nil
				}
				r := &lifecycleRecorder{}
				go func() {
					finished <- h.trackDesktop(r, owned.Executable, owned.PID, func() error { close(waited); return nil })
				}()
				<-observing
				synctest.Wait()
				select {
				case <-waited:
					t.Error("Wait reaped the child while birth observation was blocked")
				default:
				}
				close(release)
				err := <-finished
				if observationFails {
					require.ErrorContains(t, err, "observation failed")
				} else {
					require.NoError(t, err)
				}
				synctest.Wait()
				select {
				case <-waited:
				default:
					t.Fatal("Wait must start after observation finishes, including failure")
				}
				r.finish()
				if observationFails {
					require.Zero(t, h.report.Desktop.PID)
					require.Contains(t, h.report.ShutdownError, "birth was never established")
				} else {
					require.Empty(t, r.errors)
				}
			})
		})
	}
}
