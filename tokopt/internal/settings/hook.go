package settings

type HookPlanKind int

type HookPlan struct {
	Kind HookPlanKind
	Env  []string // fast: environment for processes the handler starts
	Root string   // fast: the resolved plugin root the target lives in
}
