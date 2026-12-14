// Package engine defines what the torrent engine can do: the Engine
// interface, its domain types and errors.
//
// The service layer reaches the torrent client only through Engine, so it can
// be tested with the in-memory engine of package fake. The real engine lives
// in package anacrolix; this package must not import it or anacrolix/torrent.
// Package enginetest holds the contract test that every implementation runs.
package engine
