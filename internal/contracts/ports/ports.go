// Package ports owns the shared port interfaces, value types, constants, and
// pure helper functions at the boundary between domain services and platform
// adapters.
//
// Platform adapters depend only on this package, while domain packages
// (internal/ingestion, internal/retrieval) import and type-alias these symbols
// inward. This package never imports domain business packages such as
// internal/ingestion or internal/retrieval.
package ports
