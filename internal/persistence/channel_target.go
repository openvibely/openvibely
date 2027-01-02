package persistence

type ChannelTargetProjectSummary struct {
	Total      int
	Configured bool
	ByPlatform map[string]ChannelTargetPlatformSummary
}

type ChannelTargetPlatformSummary struct {
	Total         int
	ByKind        map[string]int
	AllowAllKinds []string
}
