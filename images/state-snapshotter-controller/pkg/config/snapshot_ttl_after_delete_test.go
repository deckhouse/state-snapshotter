/*
Copyright 2026 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package config

import (
	"os"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestConfig(t *testing.T) {
	// NewConfig otherwise reads the namespace from the service account mount.
	t.Setenv(ControllerNamespaceEnv, "test")
	RegisterFailHandler(Fail)
	RunSpecs(t, "Config Suite")
}

var _ = DescribeTable("snapshot retention after deletion",
	func(value string, want time.Duration) {
		GinkgoT().Setenv(EnvSnapshotTTLAfterDelete, value)
		Expect(NewConfig().SnapshotTTLAfterDelete).To(Equal(want))
	},
	Entry("zero disables retention", "0", time.Duration(0)),
	Entry("zero with a unit disables retention", "0s", time.Duration(0)),
	Entry("a positive duration overrides the default", "48h", 48*time.Hour),
	Entry("the previous retention remains available explicitly", "720h", 720*time.Hour),
	Entry("an empty setting uses the default", "", time.Duration(0)),
	Entry("a whitespace-only setting uses the default", " \t\n", time.Duration(0)),
	Entry("a negative duration uses the default", "-1h", time.Duration(0)),
	Entry("an unsupported duration unit uses the default", "7d", time.Duration(0)),
)

var _ = It("disables retention when the setting is absent", func() {
	// Setenv registers cleanup to restore the original environment after Unsetenv.
	GinkgoT().Setenv(EnvSnapshotTTLAfterDelete, "")
	Expect(os.Unsetenv(EnvSnapshotTTLAfterDelete)).To(Succeed())
	Expect(NewConfig().SnapshotTTLAfterDelete).To(BeZero())
})
