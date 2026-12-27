package core

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// zoneEnvironment is what resolving the server's time zone reads from the machine, so that a test can supply its own.
type zoneEnvironment struct {
	// getenv reads an environment variable.
	getenv func(string) string
	// readlink reads where a symbolic link points.
	readlink func(string) (string, error)
}

func machineZoneEnvironment() zoneEnvironment {
	return zoneEnvironment{getenv: os.Getenv, readlink: os.Readlink}
}

// resolveServerZone finds the server's time zone as an IANA name, which is what a database can use to group rows by calendar day
// (Go's own time.Local is named "Local", which means nothing to it). It takes, in order: the configured name, the TZ environment
// variable, and the zone that /etc/localtime links to, which is how Linux and macOS record the machine's zone.
//
// It returns the location, and where it came from for the log. If none of them names a zone, it returns nil, and the server's days
// are left at fixed 24-hour widths. A configured name that is not a zone is an error, and the search goes on without it.
func resolveServerZone(configured string, machine zoneEnvironment) (*time.Location, string, error) {
	var configuredErr error

	if configured != "" {
		location, err := time.LoadLocation(configured)

		if err == nil && configured != "Local" {
			return location, "the configured TimeZone", nil
		}

		configuredErr = fmt.Errorf("the configured TimeZone %q is not a time zone name", configured)
	}

	// TZ can be a name, or a name that starts with a colon, or a POSIX rule such as EST5EDT, which LoadLocation knows only if it is
	// also a name in the database. Anything it does not know is skipped.
	if name := strings.TrimPrefix(machine.getenv("TZ"), ":"); name != "" && name != "Local" {
		if location, err := time.LoadLocation(name); err == nil {
			return location, "the TZ environment variable", configuredErr
		}
	}

	if target, err := machine.readlink("/etc/localtime"); err == nil {
		if name, ok := zoneNameFromPath(target); ok {
			if location, err := time.LoadLocation(name); err == nil {
				return location, "/etc/localtime", configuredErr
			}
		}
	}

	return nil, "", configuredErr
}

// zoneNameFromPath gets the name of a zone from the path of its file in the time zone database, such as
// /usr/share/zoneinfo/America/New_York or /var/db/timezone/zoneinfo/America/New_York.
func zoneNameFromPath(path string) (string, bool) {
	const marker = "zoneinfo/"

	at := strings.LastIndex(path, marker)

	if at < 0 {
		return "", false
	}

	name := path[at+len(marker):]

	// Some systems keep the database under a "posix" or "right" directory, which is not part of the name.
	name = strings.TrimPrefix(strings.TrimPrefix(name, "posix/"), "right/")

	return name, name != ""
}

// serverLocation is the server's time zone: the one that was resolved at start, and time.Local if none was, so that nothing that
// asks for it has to handle a missing one.
func (pmaas *PMAAS) serverLocation() *time.Location {
	if pmaas.serverZone != nil {
		return pmaas.serverZone
	}

	return time.Local
}

// resolveZone resolves the server's zone from its config and the machine, and logs the outcome. It is called once, at start.
func (pmaas *PMAAS) resolveZone(machine zoneEnvironment) {
	location, source, err := resolveServerZone(pmaas.config.TimeZone, machine)

	if err != nil {
		pmaas.log.Warn("the configured time zone cannot be used", "error", err)
	}

	if location == nil {
		pmaas.log.Warn("the time zone of the server has no name, so a graph's days are 24 hours from midnight UTC; set Config.TimeZone to an IANA name such as America/New_York")

		return
	}

	pmaas.serverZone = location
	pmaas.log.Info("server time zone", "zone", location.String(), "from", source)
}
