/*
Copyright 2026.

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

// Package failover_test contains the failover profile of the soak/load/
// stress/failover e2e suites. It runs the load composition with an
// additional chaos process that randomly deletes the
// objectbucket-notifications-adapter pods every SOAK_FAILOVER_MIN_INTERVAL
// to SOAK_FAILOVER_MAX_INTERVAL (default 1-5 minutes). Missed events are
// tolerated up to SOAK_MAX_MISSED_RATIO (default 20%), since a pod kill
// mid-processing can legitimately lose an event. See test/soak_e2e/README.md.
package failover_test

import (
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/functions-dev/func-operator/test/soak_e2e/framework"
)

func TestFailoverE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "failover e2e suite")
}

var suite *framework.Suite

var _ = BeforeSuite(func() {
	var err error
	suite, err = framework.SetupSuite(framework.SuiteDefaults{
		Duration:             time.Hour,
		TolerateMissedEvents: true,
	})
	Expect(err).NotTo(HaveOccurred())
})

var _ = AfterSuite(func() {
	suite.Teardown()
})

var _ = Describe("failover", func() {
	It("runs the failover scenario composition", func(ctx SpecContext) {
		Expect(framework.RunFailoverProfile(ctx, suite.Env)).To(Succeed())
	})
})
