package engines

// DeadReleaseFailures and DeadReleaseSpan are upstream's failure threshold (movie_go.go), which
// the health job (P13b) reads as dead too.
const (
	DeadReleaseFailures = deadReleaseFailures
	DeadReleaseSpan     = deadReleaseSpan
)
