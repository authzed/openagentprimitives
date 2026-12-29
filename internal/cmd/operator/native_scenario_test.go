package main

import (
	"fmt"
	"time"
)

type nativeFixtureScenario uint8

const nativeFixtureLegacyHold nativeFixtureScenario = 0

type nativeScenarioSelection struct {
	name, revision, subcommand, command string
	budget                              time.Duration
}

func nativeScenarioBudget(s nativeFixtureScenario) (time.Duration, error) {
	if s != nativeFixtureLegacyHold {
		return 0, fmt.Errorf("unknown fixed native scenario")
	}
	return 5 * time.Minute, nil
}
func selectNativeScenario(s nativeFixtureScenario) (nativeScenarioSelection, error) {
	budget, err := nativeScenarioBudget(s)
	if err != nil {
		return nativeScenarioSelection{}, err
	}
	return nativeScenarioSelection{"native-sessionhold", "native-hold-v1", "busy", holdGuestCommand, budget}, nil
}
