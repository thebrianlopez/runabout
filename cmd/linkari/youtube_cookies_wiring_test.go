package main

import "testing"

func TestYouTubeCookiesPath(t *testing.T) {
	cfg := &ServerConfig{}
	cfg.YouTube.CookiesFile = "/tmp/c.txt"
	if len(cookieArgsFor(youTubeCookiesPath(cfg))) == 0 {
		t.Fatal("expected --cookies args")
	}
	if len(cookieArgsFor(youTubeCookiesPath(nil))) != 0 {
		t.Fatal("nil cfg must omit flag")
	}
}
