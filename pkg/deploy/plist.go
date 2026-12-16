// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package deploy

import (
	"context"
	"encoding/xml"
	"io"
	"os"
	"strings"

	"github.com/bborbe/errors"
)

// ProgramPath returns the program path a launchd plist names in its
// ProgramArguments array.
//
// A brew-cask install runs /opt/homebrew/bin/attention-controller (a symlink the
// cask re-points on every upgrade) while a source install runs the path in
// ~/.local/bin — so the plist is the one place that names the binary the job
// actually executes. The deploy driver's -bin default follows it instead of
// hardcoding either layout.
func ProgramPath(ctx context.Context, plistPath string) (string, error) {
	//nolint:gosec // G304: the plist path is the deploy's own flag, not user input
	file, err := os.Open(plistPath)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "open plist %s failed", plistPath)
	}
	defer func() { _ = file.Close() }()
	program, err := parseProgramPath(ctx, file)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "parse plist %s failed", plistPath)
	}
	return program, nil
}

// parseProgramPath reads the first ProgramArguments entry out of an XML plist.
//
// Only the XML form a hand-installed launchd agent carries is parsed; a binary
// plist fails on the first token with an explicit error rather than returning
// an empty path.
func parseProgramPath(ctx context.Context, reader io.Reader) (string, error) {
	decoder := xml.NewDecoder(reader)
	parser := &programPathParser{}
	for !parser.done {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", errors.Wrap(ctx, err, "read plist token failed")
		}
		parser.handle(token)
	}
	if err := parser.validate(ctx); err != nil {
		return "", err
	}
	return parser.result, nil
}

// programPathParser walks a plist token stream until the first ProgramArguments
// string entry ends.
type programPathParser struct {
	key        strings.Builder
	program    strings.Builder
	inKey      bool
	inArray    bool
	inString   bool
	arraySeen  bool
	emptyEntry bool
	done       bool
	result     string
}

func (p *programPathParser) handle(token xml.Token) {
	switch t := token.(type) {
	case xml.StartElement:
		p.start(t.Name.Local)
	case xml.CharData:
		p.charData(t)
	case xml.EndElement:
		p.end(t.Name.Local)
	}
}

func (p *programPathParser) start(name string) {
	switch name {
	case "key":
		p.inKey = true
		p.key.Reset()
	case "array":
		if strings.TrimSpace(p.key.String()) == "ProgramArguments" {
			p.inArray = true
			p.arraySeen = true
		}
	case "string":
		if p.inArray {
			p.inString = true
		}
	}
}

func (p *programPathParser) charData(data xml.CharData) {
	if p.inKey {
		p.key.Write(data)
	}
	if p.inString {
		p.program.Write(data)
	}
}

func (p *programPathParser) end(name string) {
	switch name {
	case "key":
		p.inKey = false
	case "string":
		if p.inString {
			p.finishString()
		}
	case "array":
		p.inArray = false
	}
}

func (p *programPathParser) finishString() {
	p.done = true
	path := strings.TrimSpace(p.program.String())
	if path == "" {
		p.emptyEntry = true
		return
	}
	p.result = path
}

func (p *programPathParser) validate(ctx context.Context) error {
	switch {
	case p.result != "":
		return nil
	case p.emptyEntry:
		return errors.Errorf(ctx, "ProgramArguments[0] is empty")
	case !p.arraySeen:
		return errors.Errorf(ctx, "plist has no ProgramArguments array")
	default:
		return errors.Errorf(ctx, "ProgramArguments array has no string entry")
	}
}
