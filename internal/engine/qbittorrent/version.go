package qbittorrent

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// versionPattern splits a version of qBittorrent, e.g. v5.3.2 or v5.4.0rc1,
// into its numbers and what follows them, which only a pre-release has.
var versionPattern = regexp.MustCompile(`^v?(\d{1,9})\.(\d{1,9})\.(\d{1,9})(?:\.\d+)?(.*)$`)

// versionWarning returns why this version of qBittorrent should not be used,
// or nothing: nCore accepts stable versions only, from 5.2.2 on. The versions
// the engine cannot work with at all are refused in connect.
func versionWarning(version string) string {
	m := versionPattern.FindStringSubmatch(version)
	if m == nil {
		return fmt.Sprintf("qBittorrent reports the unknown version %q; nCore accepts stable versions only, from 5.2.2 on", version)
	}
	name := strings.TrimPrefix(version, "v")
	if m[4] != "" {
		return fmt.Sprintf("qBittorrent %s is a pre-release; nCore accepts stable versions only", name)
	}
	var numbers [3]int
	for i := range numbers {
		numbers[i], _ = strconv.Atoi(m[i+1]) // up to 9 digits: no error
	}
	if slices.Compare(numbers[:], []int{5, 2, 2}) < 0 {
		return fmt.Sprintf("qBittorrent %s is older than 5.2.2, the oldest version that nCore accepts", name)
	}
	return ""
}
