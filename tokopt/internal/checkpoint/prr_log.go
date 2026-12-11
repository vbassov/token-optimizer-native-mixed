package checkpoint

// PrrFunnel is _measure.structure_funnel.Funnel (hashed ids, tri-state fields).
type PrrFunnel struct {
	SessionKey, AgentKey, ToolKey string
	State                         *bool
	Mtime, Size, Covered          *bool
	StructElig                    *bool
	StructReason                  *string
	ExitReason                    *string
	Mode                          string
	OutputEmitted, EventWritten   bool
}
