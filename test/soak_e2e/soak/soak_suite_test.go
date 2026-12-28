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

// Package soak_test contains the soak profile of the soak/load/stress/
// failover e2e suites. It combines stable scenarios (created once, iterated
// for the whole run) with same-named and unique-named recreating scenarios,
// and runs for 4 hours by default (SOAK_DURATION overrides). See
// test/soak_e2e/README.md.
package soak_test

import (
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/functions-dev/func-operator/test/soak_e2e/framework"
)

func TestSoakE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "soak e2e suite")
}

var suite *framework.Suite

var _ = BeforeSuite(func() {
	var err error
	suite, err = framework.SetupSuite(framework.SuiteDefaults{
		Duration: 4 * time.Hour,
	})
	Expect(err).NotTo(HaveOccurred())
})

var _ = AfterSuite(func() {
	suite.Teardown()
})

var _ = Describe("soak", func() {
	It("runs the soak scenario composition", func(ctx SpecContext) {
		Expect(framework.RunSoakProfile(ctx, suite.Env)).To(Succeed())
	})
})
