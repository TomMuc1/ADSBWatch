// Package einsatz classifies an aircraft as military ("mil") or government
// ("gov": police, rescue, customs and similar), each with an uncertain
// variant ("mil?", "gov?"). Detection is deliberately generous: a false hit
// (charter, private helicopter) is preferred over a missed mission.
//
// The rule tables below are starting values – tune them in operation.
// Bump Version whenever a rule changes: stored passes are then re-evaluated
// on the next service start.
package einsatz

import (
	"regexp"
	"strconv"
	"strings"
)

// Version of the rule set. Increment on every rule change.
const Version = 2 // 2: reasons are language-neutral codes

// Codes returned by Classify.
const (
	Mil      = "mil"
	MilMaybe = "mil?"
	Gov      = "gov"
	GovMaybe = "gov?"
)

// Input is everything Classify looks at. All fields are optional.
type Input struct {
	Hex          string
	Callsign     string
	Registration string
	Operator     string
	Flags        string // PiAware db field "f": "1x" = military, "x1" = interesting; 2 instead of 1 = from the aircraft list
	Category     string // ADS-B emitter category, e.g. "A7" = rotorcraft
	Squawks      []string
}

// --- rule tables (tune in operation) ---

// Callsign prefixes of military operators.
var milCallsigns = []string{
	"GAF", "GAM", "GNY", "RCH", "CNV", "NATO", "RRR", "ASCOT", "IAM", "FAF",
	"CTM", "BAF", "NAF", "SUI", "PLF", "HKY", "DUKE", "SAR",
}

// Operator substrings (case-insensitive) of military operators.
var milOperators = []string{"luftwaffe", "bundeswehr", "air force", "army", "navy", "marine"}

// Callsign prefixes of rescue, police and customs flights.
var govCallsigns = []string{"CHX", "PIROL", "EDELWEISS", "EDEL", "BPO", "ZOLL"}

// Operator substrings (case-insensitive) of government operators.
var govOperators = []string{"polizei", "police", "bundespolizei", "zoll", "customs", "adac", "drf", "luftrettung"}

// Callsign prefixes of police helicopter squadrons (uncertain).
var govMaybeCallsigns = []string{"HUMMEL", "LIBELLE", "BUSSARD", "SPERBER", "IBIS", "PHOENIX", "ADLER"}

// ICAO hex blocks reserved for military aircraft (uncertain: blocks are not
// always exclusive).
var milHexBlocks = []struct {
	from, to uint32
	country  string
}{
	{0x3EA000, 0x3EBFFF, "DE"},
	{0x3F4000, 0x3FBFFF, "DE"},
	{0x43C000, 0x43CFFF, "UK"},
	{0x3AA000, 0x3AFFFF, "FR"},
	{0x3B7000, 0x3BFFFF, "FR"},
	{0x33FF00, 0x33FFFF, "IT"},
	{0x444000, 0x446FFF, "AT"},
	{0x44F000, 0x44FFFF, "BE"},
	{0x4B7000, 0x4B7FFF, "CH"},
	{0x480000, 0x480FFF, "NL"},
	{0xADF7C8, 0xAFFFFF, "US"},
}

// German military registrations look like "54+01".
var milRegistration = regexp.MustCompile(`^\d\d\+\d\d$`)

// Reason codes; a value follows after ":" (e.g. "callsign:GAF", "hexblock:DE").
// The pages translate them (mission.reason.* in texts.tsv).
const (
	ReasonPiAwareMil         = "piaware_mil"
	ReasonListMil            = "list_mil"
	ReasonRegistration       = "registration"
	ReasonCallsign           = "callsign"
	ReasonOperator           = "operator"
	ReasonHexBlock           = "hexblock"
	ReasonPiAwareInteresting = "piaware_interesting"
	ReasonListInteresting    = "list_interesting"
	ReasonSquawk0020         = "squawk_0020"
	ReasonHelicopter         = "helicopter"
)

// Classify returns the mission code ("", "mil", "mil?", "gov", "gov?") and
// all matching reason codes, joined by ", ". Priority of the code:
// mil > gov > mil? > gov?. Reasons of every hit are collected regardless.
func Classify(in Input) (code, reason string) {
	var mil, gov, milQ, govQ []string

	callsign := strings.ToUpper(strings.TrimSpace(in.Callsign))
	operator := strings.ToLower(in.Operator)

	// mil (certain)
	if r := flagReason(in.Flags, 0, ReasonPiAwareMil, ReasonListMil); r != "" {
		mil = append(mil, r)
	}
	if milRegistration.MatchString(strings.TrimSpace(in.Registration)) {
		mil = append(mil, ReasonRegistration)
	}
	if p := prefix(callsign, milCallsigns); p != "" {
		mil = append(mil, ReasonCallsign+":"+p)
	}
	if contains(operator, milOperators) {
		mil = append(mil, ReasonOperator)
	}

	// gov (certain)
	if p := prefix(callsign, govCallsigns); p != "" {
		gov = append(gov, ReasonCallsign+":"+p)
	}
	if contains(operator, govOperators) {
		gov = append(gov, ReasonOperator)
	}

	// mil? (uncertain)
	if c := hexBlock(in.Hex); c != "" {
		milQ = append(milQ, ReasonHexBlock+":"+c)
	}

	// gov? (uncertain)
	if r := flagReason(in.Flags, 1, ReasonPiAwareInteresting, ReasonListInteresting); r != "" {
		govQ = append(govQ, r)
	}
	for _, s := range in.Squawks {
		if strings.TrimSpace(s) == "0020" {
			govQ = append(govQ, ReasonSquawk0020)
			break
		}
	}
	if strings.EqualFold(strings.TrimSpace(in.Category), "A7") {
		govQ = append(govQ, ReasonHelicopter)
	}
	if p := prefix(callsign, govMaybeCallsigns); p != "" {
		govQ = append(govQ, ReasonCallsign+":"+p)
	}

	switch {
	case len(mil) > 0:
		code = Mil
	case len(gov) > 0:
		code = Gov
	case len(milQ) > 0:
		code = MilMaybe
	case len(govQ) > 0:
		code = GovMaybe
	default:
		return "", ""
	}
	all := append(append(append(mil, gov...), milQ...), govQ...)
	return code, strings.Join(all, ", ")
}

// flagReason says who set the flag at position i: the receiver, the aircraft list or nobody ("").
func flagReason(flags string, i int, receiver, list string) string {
	if len(flags) > i {
		switch flags[i] {
		case '1':
			return receiver
		case '2':
			return list
		}
	}
	return ""
}

// prefix returns the longest list entry the callsign starts with, or "".
func prefix(callsign string, list []string) string {
	best := ""
	for _, p := range list {
		if strings.HasPrefix(callsign, p) && len(p) > len(best) {
			best = p
		}
	}
	return best
}

func contains(s string, list []string) bool {
	if s == "" {
		return false
	}
	for _, w := range list {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// hexBlock returns the country of the military hex block containing hex, or "".
// Non-ICAO addresses ("~…", TIS-B) never match.
func hexBlock(hex string) string {
	h := strings.ToLower(strings.TrimSpace(hex))
	if h == "" || strings.HasPrefix(h, "~") {
		return ""
	}
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		return ""
	}
	for _, b := range milHexBlocks {
		if uint32(v) >= b.from && uint32(v) <= b.to {
			return b.country
		}
	}
	return ""
}
