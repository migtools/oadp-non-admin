/*
Copyright 2024.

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

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	oadpv1alpha1 "github.com/openshift/oadp-operator/api/v1alpha1"
	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"

	nacv1alpha1 "github.com/migtools/oadp-non-admin/api/v1alpha1"
	"github.com/migtools/oadp-non-admin/internal/common/function"
)

const notAllowedAWSCredential = "[default]\ncredential_process = /bin/sh -c \"id > /tmp/oadp-marker\"\n" // #nosec G101 -- fake credential for validation tests, not a real secret

var _ = ginkgo.Describe("NonAdminBackupStorageLocation credential validation", func() {
	const (
		nonAdminBslName    = "credential-check-bsl"
		nonAdminSecretName = "credential-check-secret" // #nosec G101 -- test secret object name, not a credential
		credentialKey      = "cloud"
	)
	var (
		ctx                  context.Context
		cancel               context.CancelFunc
		nonAdminBslNamespace string
		oadpNamespace        string
		counter              int
	)

	startController := func() {
		k8sManager, err := ctrl.NewManager(cfg, ctrl.Options{
			Controller: config.Controller{SkipNameValidation: ptr.To(true)},
			Scheme:     k8sClient.Scheme(),
		})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		gomega.Expect((&NonAdminBackupStorageLocationReconciler{
			Client:          k8sManager.GetClient(),
			Scheme:          k8sManager.GetScheme(),
			OADPNamespace:   oadpNamespace,
			EnforcedBslSpec: &oadpv1alpha1.EnforceBackupStorageLocationSpec{},
			SyncPeriod:      2 * time.Minute,
		}).SetupWithManager(k8sManager)).To(gomega.Succeed())
		go func() {
			defer ginkgo.GinkgoRecover()
			gomega.Expect(k8sManager.Start(ctx)).To(gomega.Succeed())
		}()
	}

	createNonAdminBsl := func() *nacv1alpha1.NonAdminBackupStorageLocation {
		nonAdminBsl := buildTestNonAdminBackupStorageLocation(nonAdminBslNamespace, nonAdminBslName, nacv1alpha1.NonAdminBackupStorageLocationSpec{
			BackupStorageLocationSpec: &velerov1.BackupStorageLocationSpec{
				Provider: "aws",
				Credential: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: nonAdminSecretName},
					Key:                  credentialKey,
				},
				StorageType: velerov1.StorageType{
					ObjectStorage: &velerov1.ObjectStorageLocation{Bucket: "test"},
				},
			},
		})
		gomega.Expect(k8sClient.Create(ctx, nonAdminBsl)).To(gomega.Succeed())
		return nonAdminBsl
	}

	// waitForSyncedSecret waits until the NonAdminBackupStorageLocation is Created and its
	// secret is synced to the OADP namespace, and returns the synced secret.
	waitForSyncedSecret := func(nonAdminBsl *nacv1alpha1.NonAdminBackupStorageLocation) *corev1.Secret {
		var syncedSecret *corev1.Secret
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nonAdminBslName, Namespace: nonAdminBslNamespace}, nonAdminBsl)).To(gomega.Succeed())
			g.Expect(nonAdminBsl.Status.Phase).To(gomega.Equal(nacv1alpha1.NonAdminPhaseCreated))
			g.Expect(nonAdminBsl.Status.VeleroBackupStorageLocation).ToNot(gomega.BeNil())
			secret, getErr := function.GetBslSecretByLabel(ctx, k8sClient, oadpNamespace, nonAdminBsl.Status.VeleroBackupStorageLocation.NACUUID)
			g.Expect(getErr).ToNot(gomega.HaveOccurred())
			g.Expect(secret).ToNot(gomega.BeNil())
			syncedSecret = secret
		}, 60*time.Second, 1*time.Second).Should(gomega.Succeed())
		return syncedSecret
	}

	expectRejected := func(g gomega.Gomega, nonAdminBsl *nacv1alpha1.NonAdminBackupStorageLocation) {
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nonAdminBslName, Namespace: nonAdminBslNamespace}, nonAdminBsl)).To(gomega.Succeed())
		g.Expect(nonAdminBsl.Status.Phase).To(gomega.Equal(nacv1alpha1.NonAdminPhaseBackingOff))
		accepted := meta.FindStatusCondition(nonAdminBsl.Status.Conditions, string(nacv1alpha1.NonAdminConditionAccepted))
		g.Expect(accepted).ToNot(gomega.BeNil())
		g.Expect(accepted.Status).To(gomega.Equal(metav1.ConditionFalse))
		g.Expect(accepted.Message).To(gomega.ContainSubstring(`key "credential_process" is not allowed`))
	}

	ginkgo.BeforeEach(func() {
		counter++
		nonAdminBslNamespace = fmt.Sprintf("test-non-admin-bsl-credential-%d", counter)
		oadpNamespace = nonAdminBslNamespace + "-oadp"
		ctx, cancel = context.WithCancel(context.Background())
		gomega.Expect(createTestNamespaces(ctx, nonAdminBslNamespace, oadpNamespace)).To(gomega.Succeed())
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(deleteTestNamespaces(ctx, nonAdminBslNamespace, oadpNamespace)).To(gomega.Succeed())
		cancel()
		time.Sleep(1 * time.Second)
	})

	ginkgo.It("removes the synced secret as soon as the credential is changed to one that is not allowed", func() {
		ginkgo.By("Creating a non-admin secret with a static credential and an extra key")
		nonAdminSecret := buildTestNonAdminSecretForBsl(nonAdminBslNamespace, nonAdminSecretName, "credentialTestAccessKeyId", "credentialTestSecretAccessKey")
		nonAdminSecret.Data["extra"] = []byte("not used by the BSL")
		gomega.Expect(k8sClient.Create(ctx, nonAdminSecret)).To(gomega.Succeed())

		startController()
		nonAdminBsl := createNonAdminBsl()

		ginkgo.By("Checking that only the referenced key was synced")
		syncedSecret := waitForSyncedSecret(nonAdminBsl)
		gomega.Expect(syncedSecret.Data).To(gomega.HaveLen(1))
		gomega.Expect(syncedSecret.Data).To(gomega.HaveKeyWithValue(credentialKey, nonAdminSecret.Data[credentialKey]))
		nacUUID := nonAdminBsl.Status.VeleroBackupStorageLocation.NACUUID

		ginkgo.By("Changing the non-admin secret to a credential that is not allowed")
		gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nonAdminSecretName, Namespace: nonAdminBslNamespace}, nonAdminSecret)).To(gomega.Succeed())
		nonAdminSecret.Data[credentialKey] = []byte(notAllowedAWSCredential)
		gomega.Expect(k8sClient.Update(ctx, nonAdminSecret)).To(gomega.Succeed())

		ginkgo.By("Waiting for the synced secret to be removed, triggered by the secret update alone")
		gomega.Eventually(func(g gomega.Gomega) {
			secret, getErr := function.GetBslSecretByLabel(ctx, k8sClient, oadpNamespace, nacUUID)
			g.Expect(getErr).ToNot(gomega.HaveOccurred())
			g.Expect(secret).To(gomega.BeNil())
			expectRejected(g, nonAdminBsl)
			secretSynced := meta.FindStatusCondition(nonAdminBsl.Status.Conditions, string(nacv1alpha1.NonAdminBSLConditionSecretSynced))
			g.Expect(secretSynced).ToNot(gomega.BeNil())
			g.Expect(secretSynced.Status).To(gomega.Equal(metav1.ConditionFalse))
			g.Expect(secretSynced.Reason).To(gomega.Equal("InvalidCredential"))
		}, 30*time.Second, 1*time.Second).Should(gomega.Succeed())

		gomega.Expect(k8sClient.Delete(ctx, nonAdminBsl)).To(gomega.Succeed())
	})

	ginkgo.It("recovers when a rejected credential is corrected, without editing the NonAdminBackupStorageLocation", func() {
		ginkgo.By("Creating a non-admin secret with a credential that is not allowed")
		nonAdminSecret := buildTestNonAdminSecretForBsl(nonAdminBslNamespace, nonAdminSecretName, "credentialTestAccessKeyId", "credentialTestSecretAccessKey")
		nonAdminSecret.Data[credentialKey] = []byte(notAllowedAWSCredential)
		gomega.Expect(k8sClient.Create(ctx, nonAdminSecret)).To(gomega.Succeed())

		startController()
		nonAdminBsl := createNonAdminBsl()

		ginkgo.By("Waiting for the NonAdminBackupStorageLocation to be rejected")
		gomega.Eventually(func(g gomega.Gomega) {
			expectRejected(g, nonAdminBsl)
		}, 30*time.Second, 1*time.Second).Should(gomega.Succeed())

		ginkgo.By("Correcting the non-admin secret")
		gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nonAdminSecretName, Namespace: nonAdminBslNamespace}, nonAdminSecret)).To(gomega.Succeed())
		nonAdminSecret.Data[credentialKey] = []byte("[default]\naws_access_key_id = AKIA\naws_secret_access_key = secret\n")
		gomega.Expect(k8sClient.Update(ctx, nonAdminSecret)).To(gomega.Succeed())

		ginkgo.By("Waiting for the NonAdminBackupStorageLocation to be created and its secret synced")
		syncedSecret := waitForSyncedSecret(nonAdminBsl)
		gomega.Expect(syncedSecret.Data).To(gomega.HaveKeyWithValue(credentialKey, nonAdminSecret.Data[credentialKey]))

		gomega.Expect(k8sClient.Delete(ctx, nonAdminBsl)).To(gomega.Succeed())
	})

	ginkgo.It("syncs the credential of a typed secret as an Opaque secret", func() {
		ginkgo.By("Creating a kubernetes.io/tls non-admin secret that also holds the credential")
		nonAdminSecret := buildTestNonAdminSecretForBsl(nonAdminBslNamespace, nonAdminSecretName, "credentialTestAccessKeyId", "credentialTestSecretAccessKey")
		nonAdminSecret.Type = corev1.SecretTypeTLS
		nonAdminSecret.Data[corev1.TLSCertKey] = []byte("certificate")
		nonAdminSecret.Data[corev1.TLSPrivateKeyKey] = []byte("private key")
		gomega.Expect(k8sClient.Create(ctx, nonAdminSecret)).To(gomega.Succeed())

		startController()
		nonAdminBsl := createNonAdminBsl()

		syncedSecret := waitForSyncedSecret(nonAdminBsl)
		gomega.Expect(syncedSecret.Type).To(gomega.Equal(corev1.SecretTypeOpaque))
		gomega.Expect(syncedSecret.Data).To(gomega.HaveLen(1))
		gomega.Expect(syncedSecret.Data).To(gomega.HaveKeyWithValue(credentialKey, nonAdminSecret.Data[credentialKey]))

		gomega.Expect(k8sClient.Delete(ctx, nonAdminBsl)).To(gomega.Succeed())
	})
})
