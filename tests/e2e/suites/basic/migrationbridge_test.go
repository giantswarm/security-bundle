package basic

import (
	"context"
	"fmt"
	"time"

	"github.com/giantswarm/clustertest/v5/pkg/logger"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// legacySourceName is a hand-written kyverno.io/v2 PolicyException, like the ones customers
	// have. It carries neither KPO's managed-by label nor the Giant Swarm team label, so
	// exception-recommender bridges it.
	legacySourceName = "e2e-legacy-source"

	// bridgeNamespace is exception-recommender's default `migrationBridges.namespace`, which the
	// bundle also makes kyverno-policy-operator reconcile, into CEL PolicyExceptions only.
	bridgeNamespace = "policy-exceptions-migrated"
	bridgeName      = legacySourceName + "-migrated"

	// bridgedWorkload is only matched by name, it never needs to exist.
	bridgedWorkload = "e2e-bridged"
	bridgedPolicy   = "require-run-as-nonroot"

	bridgeTimeout = 3 * time.Minute

	exceptionRecommenderValue = "exception-recommender"
	migratedFromAnnotation    = "policy.giantswarm.io/migrated-from"
	migrationLabel            = "policy.giantswarm.io/migration"
	targetsMatchCondition     = "gspolex-targets"
)

var celPolicyExceptionGVK = schema.GroupVersionKind{
	Group:   "policies.kyverno.io",
	Version: "v1",
	Kind:    "PolicyException",
}

// registerMigrationBridgeScenarios covers the migration of a legacy PolicyException: exception-recommender
// writes a Giant Swarm PolicyException for it (the bridge), and kyverno-policy-operator turns the
// bridge into a CEL PolicyException that Kyverno accepts in the bridge namespace.
func registerMigrationBridgeScenarios() {
	It("should bridge a legacy PolicyException into a Giant Swarm PolicyException", func() {
		ctx := context.Background()
		wc := wcClient()

		source := newUnstructured(kyvernoPolicyExceptionGVK)
		source.SetName(legacySourceName)
		source.SetNamespace(policyExceptionNamespace)
		Expect(unstructured.SetNestedSlice(source.Object, []interface{}{
			map[string]interface{}{
				"policyName": bridgedPolicy,
				"ruleNames":  []interface{}{"*"},
			},
		}, "spec", "exceptions")).To(Succeed())
		Expect(unstructured.SetNestedSlice(source.Object, []interface{}{
			map[string]interface{}{
				"resources": map[string]interface{}{
					"kinds":      []interface{}{"Deployment"},
					"names":      []interface{}{bridgedWorkload},
					"namespaces": []interface{}{scenarioNamespace},
				},
			},
		}, "spec", "match", "any")).To(Succeed())

		By(fmt.Sprintf("Creating legacy PolicyException %s/%s", policyExceptionNamespace, legacySourceName))
		Expect(wc.Create(ctx, source)).To(Succeed())

		By(fmt.Sprintf("Waiting for exception-recommender to write the bridge %s/%s", bridgeNamespace, bridgeName))
		bridge := newUnstructured(gsPolicyExceptionGVK)
		Eventually(func() error {
			return wc.Get(ctx, client.ObjectKey{Namespace: bridgeNamespace, Name: bridgeName}, bridge)
		}).WithTimeout(bridgeTimeout).WithPolling(pollingInterval).Should(Succeed())

		By("Checking the bridge")
		Expect(bridge.GetLabels()).To(HaveKeyWithValue(managedByLabel, exceptionRecommenderValue))
		Expect(bridge.GetLabels()).To(HaveKeyWithValue(migrationLabel, "exact"))
		Expect(bridge.GetAnnotations()).To(HaveKeyWithValue(migratedFromAnnotation,
			policyExceptionNamespace+"/"+legacySourceName))

		policies, _, err := unstructured.NestedStringSlice(bridge.Object, "spec", "policies")
		Expect(err).NotTo(HaveOccurred())
		Expect(policies).To(ConsistOf(bridgedPolicy))

		targets, _, err := unstructured.NestedSlice(bridge.Object, "spec", "targets")
		Expect(err).NotTo(HaveOccurred())
		Expect(targets).To(ConsistOf(SatisfyAll(
			HaveKeyWithValue("kind", "Deployment"),
			HaveKeyWithValue("names", ConsistOf(bridgedWorkload)),
			HaveKeyWithValue("namespaces", ConsistOf(scenarioNamespace)),
			HaveKeyWithValue("match", "Exact"),
		)))
	})

	It("should reconcile the bridge into a CEL PolicyException only", func() {
		ctx := context.Background()
		wc := wcClient()

		// Kyverno denies a PolicyException outside the namespaces restrict-polex-namespaces allows,
		// so this also checks that the bridge namespace is allowed.
		By(fmt.Sprintf("Waiting for kyverno-policy-operator to create the CEL PolicyException %s/%s", bridgeNamespace, bridgeName))
		celException := newUnstructured(celPolicyExceptionGVK)
		Eventually(func() error {
			return wc.Get(ctx, client.ObjectKey{Namespace: bridgeNamespace, Name: bridgeName}, celException)
		}).WithTimeout(bridgeTimeout).WithPolling(pollingInterval).Should(Succeed())

		By("Checking the generated CEL PolicyException")
		Expect(celException.GetLabels()).To(HaveKeyWithValue(managedByLabel, managedByValue))

		owners := celException.GetOwnerReferences()
		Expect(owners).To(HaveLen(1), "expected the CEL PolicyException to be owned by the bridge")
		Expect(owners[0].Kind).To(Equal(gsPolicyExceptionGVK.Kind))
		Expect(owners[0].Name).To(Equal(bridgeName))

		policyRefs, _, err := unstructured.NestedSlice(celException.Object, "spec", "policyRefs")
		Expect(err).NotTo(HaveOccurred())
		Expect(policyRefs).NotTo(BeEmpty())
		for _, ref := range policyRefs {
			Expect(ref).To(HaveKeyWithValue("name", bridgedPolicy))
		}

		conditions, _, err := unstructured.NestedSlice(celException.Object, "spec", "matchConditions")
		Expect(err).NotTo(HaveOccurred())
		Expect(conditions).To(ConsistOf(SatisfyAll(
			HaveKeyWithValue("name", targetsMatchCondition),
			HaveKeyWithValue("expression", ContainSubstring(bridgedWorkload)),
		)))

		// The bridge namespace is CEL-only: ClusterPolicies keep using the legacy source.
		By("Checking that no legacy PolicyException was generated for the bridge")
		err = wc.Get(ctx, client.ObjectKey{Namespace: bridgeNamespace, Name: bridgeName}, newUnstructured(kyvernoPolicyExceptionGVK))
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected no kyverno.io PolicyException %s/%s, got: %v", bridgeNamespace, bridgeName, err)

		logger.Log("CEL PolicyException %s/%s exempts %s/%s from %s",
			bridgeNamespace, bridgeName, scenarioNamespace, bridgedWorkload, bridgedPolicy)
	})
}

// cleanupMigrationBridgeResources deletes the legacy source, then the bridge. exception-recommender
// deletes the bridge itself once the source is gone, and the bridge owns the CEL PolicyException.
func cleanupMigrationBridgeResources(ctx context.Context) {
	wc := wcClient()

	source := newUnstructured(kyvernoPolicyExceptionGVK)
	source.SetName(legacySourceName)
	source.SetNamespace(policyExceptionNamespace)
	Expect(deleteIfExists(ctx, wc, source)).To(Succeed())

	bridge := newUnstructured(gsPolicyExceptionGVK)
	bridge.SetName(bridgeName)
	bridge.SetNamespace(bridgeNamespace)
	Expect(deleteIfExists(ctx, wc, bridge)).To(Succeed())
}
