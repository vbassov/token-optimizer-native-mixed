package checkpoint

type PtCompressionEvent struct {
	Feature, SessionID, CommandPattern, Tier, Detail string
	OriginalTokens, CompressedTokens                 int64
	Verified, QualityPreserved                       bool
}
