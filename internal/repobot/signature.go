package repobot

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
)

// failureSignature identifies a failure independently of the revision that
// reported it. Check names are sorted so the order GitHub returns them in does
// not create a new budget.
func failureSignature(checks Checks) string {
	parts := make([]string, 0, len(checks.Failing))
	for _, check := range checks.Failing {
		parts = append(parts, check.Name+"\x00"+check.Conclusion)
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}
