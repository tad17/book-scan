package version

// Version is overridden at build time:
//
//	go build -ldflags "-X github.com/tad17/book-scan/internal/version.Version=1.2.3"
var Version = "0.1.0-dev"
