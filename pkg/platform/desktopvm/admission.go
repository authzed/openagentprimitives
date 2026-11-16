package desktopvm

import (
	"fmt"
	"time"
)

func (l Limits) validate() error {
	if l.MaxConcurrent < 0 || l.MaxQueued <= 0 || l.MaxRecords <= 0 || l.CPUs <= 0 || l.MemoryBytes <= 0 || l.DiskBytes <= 0 || l.OutputBytes <= 0 || l.FileBytes <= 0 || l.Files <= 0 || l.MaxDuration <= 0 {
		return fmt.Errorf("all resource, queue, record, output, file and duration ceilings are required")
	}
	return nil
}
func (l Limits) accepts(r ProvisionRequest, now time.Time) error {
	if r.Resources.CPUs <= 0 || r.Resources.CPUs > l.CPUs || r.Resources.MemoryBytes <= 0 || r.Resources.MemoryBytes > l.MemoryBytes || r.Resources.DiskBytes <= 0 || r.Resources.DiskBytes > l.DiskBytes {
		return fmt.Errorf("resource request exceeds configured ceilings")
	}
	if !r.AbsoluteExpiry.After(now) || r.AbsoluteExpiry.Sub(now) > l.MaxDuration {
		return fmt.Errorf("absolute expiry outside configured ceiling")
	}
	return nil
}
