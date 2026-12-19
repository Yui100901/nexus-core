package global

import (
	"errors"
	"os"
	"strings"
)

func seatMode() string {
	return strings.ToLower(strings.TrimSpace(os.Getenv("NEXUS_SEAT_MODE")))
}

func ValidateSeatMode() error {
	switch seatMode() {
	case "", "memory", "database":
		return nil
	default:
		return errors.New("NEXUS_SEAT_MODE must be memory or database")
	}
}

func DatabaseSeatsEnabled() bool {
	return seatMode() == "database"
}
