package checkpoint

// PrrSavings is one planned savings_events row.
type PrrSavings struct {
	EventType, SessionID, Detail, Model string
	Tokens                              int64
	Cost                                float64
	Uuid                                any
	Unjoinable                          int64
}
