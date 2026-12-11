//go:build windows

package main

// av_counted_windows.go: `tokopt counted-total [--json]`
// (counted_headline.main): the counted savings headline, what is estimated on
// top of it, and the corrections of the last 90 days. Reads trends.db only.

import (
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func runCountedTotal(args []string) int {
	return avRun(args, func(x *avCtx, rest []string) int {
		asJSON := false
		for _, a := range rest {
			if a != "--json" {
				x.c.Warn("usage: tokopt counted-total [--json]\n")
				return 2
			}
			asJSON = true
		}
		db, ok := platform.SqlConnectRO(x.db.TrendsDB, 100*time.Millisecond)
		overall, changes := pyx.JsonObj{}, []any{}
		if ok {
			defer db.Close()
		}
		data := dbSvCloseHeadlineOf(x.db, dbSvCloseTotal(db, ok), false)
		if ok {
			overall = dbSvCloseTotalOverall(db)
			changes = dbSvCloseCorrections(db, x.db.Now().UTC().Format("2006-01-02"))
		}
		if asJSON {
			x.c.Print(quality.JsonDumpsIndent(quality.JsonObjSet(data, "corrections", changes), true))
			return 0
		}
		money := func(v any) string {
			n, isNum := pyx.PtQNumOf(v)
			if !isNum {
				pyx.PtQFail("counted_total_amount_type")
			}
			return "$" + upsCommas(strconv.FormatFloat(n.Float(), 'f', 2, 64))
		}
		display, _ := dbSvStoryGet(data, "display").(pyx.JsonObj)
		line, _ := dbSvStoryGet(display, "long").(string)
		if line == "" {
			since := "install"
			if v := dbSvStoryGet(data, "since"); dbcore.DbPricingSQLTruthy(v) {
				since = pyx.PtQStr(v)
			}
			line = money(dbSvStoryGet(data, "usd")) + " counted since " + since
		}
		x.c.Print(line)
		if v := dbSvStoryGet(overall, "estimated_usd"); v != nil {
			x.c.Print("Estimated on top (can move): " + money(v))
		}
		if v := dbSvStoryGet(overall, "last_30d_usd"); v != nil {
			x.c.Print("Last 30 days (moves as days roll off): " + money(v))
		}
		for _, change := range changes {
			c, isObj := change.(pyx.JsonObj)
			if !isObj {
				continue
			}
			delta, isNum := pyx.PtQNumOf(dbSvStoryGet(c, "delta_usd"))
			if !isNum {
				pyx.PtQFail("counted_total_delta_type")
			}
			sign := "+"
			if pyx.LT(delta, pyx.I(0)) {
				sign = "-"
			}
			x.c.Print(pyx.PtQStr(dbSvStoryGet(c, "date")) + "  " + sign + money(pyx.AbsN(delta).Value()) +
				"  " + pyx.PtQStr(dbSvStoryGet(c, "reason")))
		}
		return 0
	})
}
