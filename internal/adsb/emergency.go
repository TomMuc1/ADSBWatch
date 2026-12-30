package adsb

// EmergencySquawk reports whether squawk is 7500, 7600 or 7700.
func EmergencySquawk(squawk string) bool {
	switch squawk {
	case "7500", "7600", "7700":
		return true
	}
	return false
}

// EmergencyStatus reports whether the receiver's emergency status is general, unlawful,
// nordo, minfuel or downed. "lifeguard" (medical flight), "none" and unknown texts are no emergency.
func EmergencyStatus(status string) bool {
	switch status {
	case "general", "unlawful", "nordo", "minfuel", "downed":
		return true
	}
	return false
}
