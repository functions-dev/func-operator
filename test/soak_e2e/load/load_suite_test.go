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

// Package load_test contains the load profile of the soak/load/stress/
// failover e2e suites. It runs the same scenarios as the soak profile but
// with more instances (SOAK_LOAD_INSTANCES, default 10 per kind) and
// multiple parallel invocations per scenario (SOAK_PARALLEL_INVOCATIONS,
// default 3), for 1 hour by default (SOAK_DURATION overrides). See
// test/soak_e2e/README.md.
package load_test

import (
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/functions-dev/func-operator/test/soak_e2e/framework"
)

func TestLoadE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "load e2e suite")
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

var _ = Describe("load", func() {
	It("runs the load scenario composition", func(ctx SpecContext) {
		Expect(framework.RunLoadProfile(ctx, suite.Env)).To(Succeed())
	})
})
