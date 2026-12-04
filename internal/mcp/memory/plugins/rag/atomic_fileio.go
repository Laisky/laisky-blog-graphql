package rag

import "github.com/Laisky/laisky-blog-graphql/internal/mcp/files"

// AtomicFileService exposes the same native transaction boundary used by
// ordinary FileIO; it must not substitute a separate storage namespace.
func (p *Plugin) AtomicFileService() *files.Service { return p.inner }
