package settings

import (
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// snMapKeys is the sorted entry names of the top-level map key.
func snMapKeys(t *testing.T, doc, key string) string {
	t.Helper()
	m, _ := pyx.DictGetOr(testkit.Parse(t, doc), key, nil).(pyx.Dict)
	ks := snKeys(m)
	sort.Strings(ks)
	return strings.Join(ks, ",")
}

// Disabling and editing servers while another program adds and edits others:
// both writers' entries survive.
func TestSnSettingsConcurrentServersAreMerged(t *testing.T) {
	const before = `{"mcpServers": {"off": {"command": "a"}, "edit": {"command": "b"}, "their": {"command": "c"}},
 "_disabledMcpServers": {"back": {"command": "d"}}, "env": {"A": "1"}}`
	const theirs = `{"mcpServers": {"off": {"command": "a"}, "edit": {"command": "b"}, "their": {"command": "C"}, "added": {}},
 "_disabledMcpServers": {"back": {"command": "d"}, "theirOff": {}}, "env": {"A": "1", "T": "x"}}`
	for _, licensed := range []bool{false, true} {
		c, p, _ := snSettingsCtx(t)
		testkit.WriteFile(t, p, before)
		d, ok := SsSettingsReadForWrite(c)
		if !ok {
			t.Fatal("read failed")
		}
		testkit.WriteFile(t, p, theirs)
		if err := os.Chtimes(p, time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		servers := SsObjDel(SsObjCopy(pyx.DictGetOr(d, "mcpServers", nil).(pyx.Dict)), "off")
		servers = quality.JsonObjSet(servers, "edit", pyx.Dict{{K: "command", V: "B"}})
		servers = quality.JsonObjSet(servers, "back", pyx.Dict{{K: "command", V: "d"}})
		d = quality.JsonObjSet(SsObjCopy(d), "mcpServers", servers)
		disabled := pyx.Dict{{K: "off", V: pyx.Dict{{K: "command", V: "a"}}}}
		if licensed { // enabling the last disabled server removes the key
			d = SsObjDel(d, "_disabledMcpServers")
			if !SsMisc2WriteRemovingAs(c, d, "_disabledMcpServers", true) {
				t.Fatalf("write refused: %s", c.Settings.LastRefusal)
			}
		} else {
			d = quality.JsonObjSet(d, "_disabledMcpServers", disabled)
			if !SsWriteSettingsUser(c, d) {
				t.Fatalf("write refused: %s", c.Settings.LastRefusal)
			}
		}
		after := testkit.MustRead(t, p)
		if got := snMapKeys(t, after, "mcpServers"); got != "added,back,edit,their" {
			t.Errorf("licensed=%v: servers %s", licensed, got)
		}
		wantOff := "off,theirOff"
		if licensed {
			wantOff = "theirOff"
		}
		if got := snMapKeys(t, after, "_disabledMcpServers"); got != wantOff {
			t.Errorf("licensed=%v: disabled %s", licensed, got)
		}
		if got := snMapKeys(t, after, "env"); got != "A,T" {
			t.Errorf("licensed=%v: env %s", licensed, got)
		}
		if !strings.Contains(after, `"C"`) || !strings.Contains(after, `"B"`) {
			t.Errorf("licensed=%v: an edit was lost: %s", licensed, after)
		}
	}
}

// ssMergeMine is what the re-merge after a refused write applies too.
func TestSnMergeMineByEntry(t *testing.T) {
	load := func(s string) pyx.Dict { return testkit.Parse(t, s) }
	base := load(`{"env": {"A": "1", "B": "2"}, "model": "x"}`)
	mine := load(`{"env": {"A": "1", "C": "3"}, "model": "y", "mcpServers": {"m": {}}}`)
	fresh := load(`{"env": {"A": "9", "B": "2", "T": "t"}, "model": "x", "mcpServers": {"t": {}}}`)
	got := pyx.Dumps(ssMergeMine(base, fresh, mine), false, true)
	want := pyx.Dumps(load(`{"env": {"A": "9", "T": "t", "C": "3"}, "model": "y", "mcpServers": {"t": {}, "m": {}}}`), false, true)
	if got != want {
		t.Errorf("merged %s\nwant %s", got, want)
	}
}
