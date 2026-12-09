package spec

import (
	"slices"
	"strings"
)

// AllowsSubcommand reports whether an allowSubcommands list admits the
// toolkit subcommand at path.
//
// This is THE reading of allowSubcommands, and every party that needs one
// calls it: the validator that decides whether a call dispatches, the sandbox
// tool that publishes its permission surface, and the AgentClass controller
// that reasons at admission about which checks a class can reach. They used to
// carry a copy each, and the copies disagreed about an empty list — the
// validator denied everything while the other two treated it as "no
// narrowing". A rule about what a class can call has to be the rule dispatch
// applies, so it lives here once.
//
// Entries are space-joined subcommand paths, matched exactly; the bare binary
// (path: []) is the empty string. An empty list admits nothing. It takes the
// list rather than a *Spec because the controller holds the CR's list and has
// no reason to convert the whole document to ask one question of it.
func AllowsSubcommand(allow, path []string) bool {
	return AllowsSubcommandNamed(allow, strings.Join(path, " "))
}

// AllowsSubcommandNamed is AllowsSubcommand for a caller that already holds
// the space-joined name — the validator, whose parsed call carries it as
// Call.Subcommand.
func AllowsSubcommandNamed(allow []string, name string) bool {
	return slices.Contains(allow, name)
}
