// Package buildinfo exposes version metadata injected at build time via -ldflags.
package buildinfo

// Version and Commit are overwritten by the Dockerfile:
//
//	-ldflags "-X sagarsetu/pkg/buildinfo.Version=1.2.3 -X sagarsetu/pkg/buildinfo.Commit=abc123"
var (
	Version = "dev"
	Commit  = "unknown"
)
