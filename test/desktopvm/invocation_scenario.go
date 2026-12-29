//go:build desktopvm

package desktopvm

type invocationScenario uint8

const (
	invocationSmoke invocationScenario = iota
	invocationOfflineKind
	invocationAdminStop
)
