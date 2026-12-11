package platform

// PtPluginRoot is the resolved plugin root this process runs from (prices.json,
// the plugin's scripts and binary live under it). It is set once at start:
// main() sets exFindPluginRoot() for a command, the hook front door
// (fd_front.go) sets the hook plan's root. Only a command that names its root
// explicitly (--plugin-root, a dashboard context) replaces it afterwards.
var PtPluginRoot string
