// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package deploy_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/deploy"
)

const plistTemplate = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>com.github.bborbe.attention-controller</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>-listen=localhost:18080</string>
	</array>
</dict>
</plist>
`

var _ = Describe("ProgramPath", func() {
	writePlist := func(content string) string {
		path := filepath.Join(GinkgoT().TempDir(), "job.plist")
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
		return path
	}

	DescribeTable("resolves the program path named by the plist",
		func(program string) {
			path := writePlist(strings.Replace(plistTemplate, "%s", program, 1))

			resolved, err := deploy.ProgramPath(context.Background(), path)

			Expect(err).NotTo(HaveOccurred())
			Expect(resolved).To(Equal(program))
		},
		Entry("brew cask symlink", "/opt/homebrew/bin/attention-controller"),
		Entry("source install path", "/Users/test/.local/bin/attention-controller"),
	)

	It("refuses a plist with no ProgramArguments array", func() {
		path := writePlist(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>Label</key><string>com.github.bborbe.attention-controller</string></dict></plist>`)

		_, err := deploy.ProgramPath(context.Background(), path)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no ProgramArguments"))
	})

	It("refuses an empty ProgramArguments array", func() {
		path := writePlist(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>ProgramArguments</key><array></array></dict></plist>`)

		_, err := deploy.ProgramPath(context.Background(), path)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no string entry"))
	})

	It("refuses a missing plist file", func() {
		_, err := deploy.ProgramPath(
			context.Background(), filepath.Join(GinkgoT().TempDir(), "absent.plist"),
		)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("open plist"))
	})
})
