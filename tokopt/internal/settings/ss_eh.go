package settings

// SsEHBlocks maps a block key to its implementation.
var SsEHBlocks = map[string]SsStep{}

// SsEHRegister is called from an init() of a ss_eh_*.go file.
func SsEHRegister(key string, fn SsStep) { SsEHBlocks[key] = fn }
