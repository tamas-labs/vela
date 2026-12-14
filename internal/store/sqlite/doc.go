// Package sqlite keeps the daemon's state in an SQLite database, through the
// pure Go driver modernc.org/sqlite. It opens the database and brings its
// schema up to date with the migrations embedded in the binary. The database
// is in WAL mode, so a crash loses no committed change; Close writes the log
// back into the database file.
package sqlite
