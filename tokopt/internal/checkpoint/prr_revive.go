package checkpoint

// PrrRevive is a planned first_read_revive.serve.
type PrrRevive struct {
	Key, SafeContent, SafePath, Language, Band string
	OrigChars                                  int
	MtimeNS, Size                              int64
	Serve                                      bool // the outline passes the cap and token checks
	StdoutJSON                                 string
	OrigTokens, ReplTokens                     int64
	ToolUseID, ParentSID                       string
}
