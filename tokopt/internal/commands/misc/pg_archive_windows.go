//go:build windows

package cmdmisc

// pg_archive_windows.go: `tokopt archive-cleanup [SESSION_ID]`, the port of
// measure.py archive-cleanup (quality_archive.archive_cleanup).
//
// Every manifest is read before the first deletion, so a value the port
// cannot judge hands off (exit 75) with nothing deleted. Python only skips a
// session directory that is a symlink; a junction (which Path.is_symlink()
// does not see) is skipped here too, and a linked tool-archive root is
// refused: deletions never go through a link (pg_tree_windows.go).

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// pgArchiveRetentionHours is _ARCHIVE_RETENTION_HOURS
// (_int_env("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS", 168)); warn is the
// stderr line _int_env prints for an invalid value.
func pgArchiveRetentionHours() (hours int64, warn string) {
	const key = "TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS"
	raw := pyx.StripSpace(os.Getenv(key))
	if raw == "" {
		return posttool.ArchiveRetentionHours, ""
	}
	v, valid, sure := pyx.IntStr(raw)
	if !sure {
		pyx.Fail("retention hours this port cannot parse")
	}
	if !valid {
		return posttool.ArchiveRetentionHours, "[Token Optimizer] Warning: invalid " + key + "=" + pyx.ReprStr(raw) +
			", using default " + strconv.Itoa(posttool.ArchiveRetentionHours) + "\n"
	}
	return v, ""
}

// pgManifestTotals counts a session archive's manifest.jsonl: one result per
// JSON line, "chars" summed (_measure archive_cleanup's inner loop).
func pgManifestTotals(dir string) (count, chars int64) {
	path := filepath.Join(dir, "manifest.jsonl")
	if !quality.PtQExists(path) {
		return 0, 0
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0 // OSError: pass
	}
	if !utf8.Valid(data) {
		pyx.Fail("manifest.jsonl that is not UTF-8") // UnicodeDecodeError escapes in Python
	}
	for _, line := range strings.Split(analytics.SsPyText(data), "\n") {
		line = pyx.StripSpace(line)
		if line == "" {
			continue
		}
		v, err := pyx.Loads(line)
		if err == pyx.ErrPyJSONUnsure {
			pyx.Fail("manifest line this port cannot decode")
		}
		if err != nil {
			continue // JSONDecodeError
		}
		entry, isObj := v.(pyx.Dict)
		if !isObj {
			pyx.Fail("manifest entry that is not a dict") // AttributeError escapes
		}
		count++
		switch x := pyx.DictGetOr(entry, "chars", int64(0)).(type) {
		case int64:
			chars += x
		case bool:
			if x {
				chars++
			}
		case json.Number:
			n, valid, sure := pyx.IntStr(string(x))
			if !valid || !sure || !pyx.NumberIsInt(x) {
				pyx.Fail("manifest chars that is not a plain int")
			}
			chars += n
		default:
			pyx.Fail("manifest chars that is not an int")
		}
	}
	return count, chars
}

func RunArchiveCleanup(args []string) int {
	sid, haveSID := "", false
	for _, a := range args {
		if strings.HasPrefix(a, "--") {
			continue
		}
		sid, haveSID = a, true
		break
	}
	warn := ""
	code := mcWithContext(func(c *settings.SsCtx, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		var hours int64
		hours, warn = pgArchiveRetentionHours()
		root := filepath.Join(c.Snap, "tool-archive")
		if PgIsReparse(root) && !pgIsLink(root) {
			line("[Tool Archive] " + root + " is a junction or other reparse point; not following it. Nothing cleaned.")
			return 0
		}
		if !platform.IsDirFollow(root) || pgIsLink(root) {
			line("[Tool Archive] No archive directory found. Nothing to clean.")
			return 0
		}

		if haveSID && sid != "" {
			clean := pyx.SanitizeSessionID(sid)
			target := filepath.Join(root, clean)
			if PgIsReparse(target) {
				line("[Tool Archive] Skipping symlink: " + clean)
				return 0
			}
			if !platform.PgIsRealDir(target) {
				line("[Tool Archive] No archive found for session " + clean + ".")
				return 0
			}
			n, chars := pgManifestTotals(target)
			_ = PgRemoveTree(target) // ignore_errors=True
			line("[Tool Archive] Cleaned session " + clean + ": " + pyx.Itoa64(n) + " results, " +
				ledger.DbDetectComma(chars) + " chars freed.")
			return 0
		}

		// Plan first: every manifest is read before anything is deleted.
		cutoff := float64(time.Now().UnixNano())/1e9 - float64(hours*3600)
		entries, err := os.ReadDir(root)
		if err != nil {
			pyx.Fail("tool-archive that does not list") // iterdir raises in Python
		}
		var stale []string
		var cleaned, cleanedChars int64
		for _, e := range entries {
			sd := filepath.Join(root, e.Name())
			if !platform.PgIsRealDir(sd) {
				continue // a link, a junction or a file
			}
			st, err := os.Stat(sd)
			if err != nil {
				continue
			}
			if float64(st.ModTime().UnixNano())/1e9 < cutoff {
				n, chars := pgManifestTotals(sd)
				cleaned += n
				cleanedChars += chars
				stale = append(stale, sd)
			}
		}
		for _, sd := range stale {
			_ = PgRemoveTree(sd) // ignore_errors=True
		}
		h := pyx.Itoa64(hours)
		if cleaned != 0 {
			line("[Tool Archive] Cleaned " + pyx.Itoa64(cleaned) + " archived results (" + ledger.DbDetectComma(cleanedChars) +
				" chars) older than " + h + "h.")
		} else {
			line("[Tool Archive] No stale archives to clean (all < " + h + "h old).")
		}
		if rest, err := os.ReadDir(root); err == nil && len(rest) == 0 && platform.PgIsRealDir(root) {
			_ = hookmisc.SsDmn2Rmdir(root)
		}
		return 0
	})
	if code != keepwarm.DmExitHandoff && warn != "" {
		_, _ = io.WriteString(platform.TextStdout(os.Stderr), warn)
	}
	return code
}
