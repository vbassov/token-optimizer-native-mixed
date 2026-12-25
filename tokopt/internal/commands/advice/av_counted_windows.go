//go:build windows

package advice

// av_counted_windows.go: `tokopt counted-total [--json]`
// (counted_headline.main): the counted savings headline, what is estimated on
// top of it, and the corrections of the last 90 days. Reads trends.db only.

import (
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/prompt"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func RunCountedTotal(args []string) int {
	return cmdmisc.AvRun(args, func(x *analytics.AvCtx, rest []string) int {
		asJSON := false
		for _, a := range rest {
			if a != "--json" {
				x.C.Warn("usage: tokopt counted-total [--json]\n")
				return 2
			}
			asJSON = true
		}
		db, ok := platform.SQLConnectRO(x.Db.TrendsDB, 100*time.Millisecond)
		overall, changes := pyx.Dict{}, []any{}
		if ok {
			defer db.Close()
		}
		data := analytics.DbSvCloseHeadlineOf(x.Db, analytics.DbSvCloseTotal(db, ok), false)
		if ok {
			overall = analytics.DbSvCloseTotalOverall(db)
			changes = analytics.DbSvCloseCorrections(db, x.Db.Now().UTC().Format("2006-01-02"))
		}
		if asJSON {
			x.C.Print(quality.JsonDumpsIndent(quality.JsonObjSet(data, "corrections", changes), true))
			return 0
		}
		money := func(v any) string {
			n, isNum := pyx.NumOf(v)
			if !isNum {
				pyx.Fail("counted_total_amount_type")
			}
			sign, f := "", n.Float()
			if f < 0 {
				sign, f = "-", -f
			}
			return sign + "$" + prompt.Commas(strconv.FormatFloat(f, 'f', 2, 64))
		}
		display, _ := analytics.DbSvStoryGet(data, "display").(pyx.Dict)
		line, _ := analytics.DbSvStoryGet(display, "long").(string)
		if line == "" {
			since := "install"
			if v := analytics.DbSvStoryGet(data, "since"); dbcore.PricingSQLTruthy(v) {
				since = pyx.Str(v)
			}
			line = money(analytics.DbSvStoryGet(data, "usd")) + " counted since " + since
		}
		x.C.Print(line)
		if v := analytics.DbSvStoryGet(overall, "estimated_usd"); v != nil {
			x.C.Print("Estimated on top (can move): " + money(v))
		}
		if v := analytics.DbSvStoryGet(overall, "last_30d_usd"); v != nil {
			x.C.Print("Last 30 days (moves as days roll off): " + money(v))
		}
		for _, change := range changes {
			c, isObj := change.(pyx.Dict)
			if !isObj {
				continue
			}
			delta, isNum := pyx.NumOf(analytics.DbSvStoryGet(c, "delta_usd"))
			if !isNum {
				pyx.Fail("counted_total_delta_type")
			}
			sign := "+"
			if pyx.LT(delta, pyx.I(0)) {
				sign = "-"
			}
			x.C.Print(pyx.Str(analytics.DbSvStoryGet(c, "date")) + "  " + sign + money(pyx.AbsN(delta).Value()) +
				"  " + pyx.Str(analytics.DbSvStoryGet(c, "reason")))
		}
		return 0
	})
}
