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

// Package stress_test contains the stress profile of the soak/load/stress/
// failover e2e suites. Like load, but it increases the number of concurrent
// scenarios every SOAK_STRESS_STEP (default 10m) by
// SOAK_STRESS_STEP_INSTANCES (default 2), up to SOAK_STRESS_MAX_INSTANCES
// (default 50), for 1 hour by default (SOAK_DURATION overrides). See
// test/soak_e2e/README.md.
package stress_test

import (
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/functions-dev/func-operator/test/soak_e2e/framework"
)

func TestStressE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "stress e2e suite")
}

var suite *framework.Suite

var _ = BeforeSuite(func() {
	var err error
	suite, err = framework.SetupSuite(framework.SuiteDefaults{
		Duration: time.Hour,
	})
	Expect(err).NotTo(HaveOccurred())
})

var _ = AfterSuite(func() {
	suite.Teardown()
})

var _ = Describe("stress", func() {
	It("runs the stress scenario composition", func(ctx SpecContext) {
		Expect(framework.RunStressProfile(ctx, suite.Env)).To(Succeed())
	})
})
