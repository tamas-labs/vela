// Package qbt is a client of the qBittorrent WebUI API, for the qBittorrent
// engine. It needs WebAPI 2.11 or later (qBittorrent 5.0 and later), covers
// the calls that engine makes, and uses the standard library only.
//
// The client logs in with a user name and a password, and keeps the session
// cookie in a cookie jar. When the session has expired (403) it logs in
// again, once, and repeats the call. After a failed login it does not try
// again for a while, because qBittorrent bans an address after a few failed
// logins, and the ban would lock out vela, which calls from 127.0.0.1. The
// password and the session cookie appear in no log line and no error.
//
// Every call is a POST, which qBittorrent accepts for every method; a reply
// is read up to a limit, so a broken one cannot take much memory.
package qbt
