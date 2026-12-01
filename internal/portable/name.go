// Package portable compares archive member names across common desktop filesystems.
package portable

import (
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Key deliberately groups canonical spelling and case variants. Restore checks
// the actual target filesystem before treating a candidate pair as a collision.
func Key(name string) string {
	for i := 0; i < len(name); i++ {
		if name[i] >= 0x80 {
			return norm.NFC.String(cases.Fold().String(name))
		}
	}
	return strings.ToLower(name)
}
