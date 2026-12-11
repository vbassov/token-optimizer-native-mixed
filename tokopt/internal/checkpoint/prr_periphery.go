package checkpoint

// PrrPeriphery is what _inject_periphery_skeletons writes.
type PrrPeriphery struct {
	StdoutJSON string   // _emit_pretool_response(None, None, text)
	Shown      []string // the paths whose maps were included, in order
	Keys       []string // _marker_key("active_fr", p) per shown path
	Language   string
	Band       string
	ToolUseID  string
}
