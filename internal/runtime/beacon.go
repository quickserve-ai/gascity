package runtime

import (
	"strings"
	"time"
)

const (
	beaconSeparator  = " \u2022 "
	beaconTimeLayout = "2006-01-02T15:04:05"
)

// FormatBeacon returns a startup identification string that appears in
// the agent's initial prompt. When an agent crashes and restarts in a
// new session, this beacon makes the predecessor session discoverable
// in tools like Claude Code's /resume picker.
//
// Format: [city-name] agent-name • timestamp
//
// If includePrimeInstruction is true, the beacon also tells the agent
// to run "gc prime" manually. This is needed for non-hook agents that
// won't auto-run gc prime on session restart.
func FormatBeacon(cityName, agentName string, includePrimeInstruction bool) string {
	return FormatBeaconAt(cityName, agentName, includePrimeInstruction, time.Now())
}

// FormatBeaconAt is like FormatBeacon but accepts an explicit time
// for testability.
func FormatBeaconAt(cityName, agentName string, includePrimeInstruction bool, t time.Time) string {
	beacon := "[" + cityName + "] " + agentName + beaconSeparator + t.Format(beaconTimeLayout)
	if includePrimeInstruction {
		beacon += "\n\nRun `gc prime` to initialize your context."
	}
	return beacon
}

// CutBeacon splits text that opens with a beacon line: the beacon's identity
// ("[city-name] agent-name", without its time) and everything after that
// line. ok is false when the first line is not a beacon.
func CutBeacon(text string) (identity, rest string, ok bool) {
	line, rest, _ := strings.Cut(text, "\n")
	i := strings.LastIndex(line, beaconSeparator)
	if i < 0 || !strings.HasPrefix(line, "[") {
		return "", "", false
	}
	if _, err := time.Parse(beaconTimeLayout, line[i+len(beaconSeparator):]); err != nil {
		return "", "", false
	}
	return line[:i], rest, true
}
