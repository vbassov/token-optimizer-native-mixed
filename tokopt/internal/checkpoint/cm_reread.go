package checkpoint

// CmServed is what try_outline returns to deny with.
type CmServed struct {
	Reason, Context string
	OutlineTokens   int64
}
