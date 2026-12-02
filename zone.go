package main

import (
	"os"
	"strings"
	"time"
	_ "time/tzdata" // zone data built in, Android keeps its own in another format
)

// setLocalZone makes time.Local the phone's time zone. Go uses UTC on Android
// unless TZ is set, so times in notifications and messages were an hour off.
func setLocalZone() {
	name := strings.TrimSpace(os.Getenv("TZ"))
	if name == "" {
		name = getprop("persist.sys.timezone")
	}
	if name == "" {
		return
	}
	if loc, err := time.LoadLocation(name); err == nil {
		time.Local = loc
	}
}
