// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"crypto/rand"
	"encoding/hex"
	"html"
	"strings"
)

// BoardTokenMetaName is the meta tag the served board page carries. The page's
// own JavaScript reads it and sends it back as the X-Board-Token header, so
// holding the token is evidence the request came from a page the controller
// handed out rather than from a caller that chose a header.
const BoardTokenMetaName = "board-token"

// MintBoardToken returns a fresh 256-bit token, hex encoded.
//
// It is minted per process start and never persisted: a token that survives a
// restart is a token an attacker can wait out, and the board page re-reads it on
// every load anyway.
func MintBoardToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// injectBoardToken adds the token's meta tag to the served document.
//
// It injects immediately after <head> rather than through a template marker:
// the document is Vite's build output, and a marker the build does not preserve
// would fail silently — the page would load, send no header, and every board
// answer would read as unverified with nothing pointing at the cause.
//
// An empty token injects nothing, which is the correct behaviour for a build
// that serves no page.
func injectBoardToken(document string, boardToken string) string {
	if boardToken == "" {
		return document
	}
	meta := `<meta name="` + BoardTokenMetaName + `" content="` + html.EscapeString(
		boardToken,
	) + `">`
	return strings.Replace(document, "<head>", "<head>"+meta, 1)
}
