//go:build windows

package main

// av_counted_windows.go: `tokopt counted-total [--json]`
// (counted_headline.main): the counted savings headline, what is estimated on
// top of it, and the corrections of the last 90 days. Reads trends.db only.

import (
	"strconv"
	"time"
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
		db, ok := sqlConnectRO(x.db.TrendsDB, 100*time.Millisecond)
		overall, changes := jsonObj{}, []any{}
		if ok {
			defer db.close()
		}
		data := dbSvCloseHeadlineOf(x.db, dbSvCloseTotal(db, ok), false)
		if ok {
			overall = dbSvCloseTotalOverall(db)
			changes = dbSvCloseCorrections(db, x.db.Now().UTC().Format("2006-01-02"))
		}
		if asJSON {
			x.c.Print(jsonDumpsIndent(jsonObjSet(data, "corrections", changes), true))
			return 0
		}
		money := func(v any) string {
			n, isNum := ptQNumOf(v)
			if !isNum {
				ptQFail("counted_total_amount_type")
			}
			return "$" + upsCommas(strconv.FormatFloat(n.float(), 'f', 2, 64))
		}
		display, _ := dbSvStoryGet(data, "display").(jsonObj)
		line, _ := dbSvStoryGet(display, "long").(string)
		if line == "" {
			since := "install"
			if v := dbSvStoryGet(data, "since"); dbPricingSQLTruthy(v) {
				since = ptQStr(v)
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
			c, isObj := change.(jsonObj)
			if !isObj {
				continue
			}
			delta, isNum := ptQNumOf(dbSvStoryGet(c, "delta_usd"))
			if !isNum {
				ptQFail("counted_total_delta_type")
			}
			sign := "+"
			if pyLT(delta, pyI(0)) {
				sign = "-"
			}
			x.c.Print(ptQStr(dbSvStoryGet(c, "date")) + "  " + sign + money(pyAbsN(delta).value()) +
				"  " + ptQStr(dbSvStoryGet(c, "reason")))
		}
		return 0
	})
}
