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
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/robfig/cron/v3"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	ctrlhandler "sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlpredicate "sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	nacv1alpha1 "github.com/migtools/oadp-non-admin/api/v1alpha1"
	"github.com/migtools/oadp-non-admin/internal/common/constant"
	"github.com/migtools/oadp-non-admin/internal/common/function"
)

const nonAdminScheduleHistoryLimit = 5

// veleroGeneratedBackupTimestampSuffixLength is the length Velero appends to a Schedule name to
// form each generated Backup name, for example "-20060102150405".
const veleroGeneratedBackupTimestampSuffixLength = 15

// scheduleNACUUIDMaxLength bounds the backing Velero Schedule name so every generated Backup name
// (scheduleName + timestamp suffix) stays within the Kubernetes label value limit. NAC reuses the
// generated Backup name as the value of the nab-synced-from-nacuuid and nab-origin-nacuuid labels.
const scheduleNACUUIDMaxLength = constant.MaximumNacObjectNameLength - veleroGeneratedBackupTimestampSuffixLength

// scheduleRejectRequeueInterval is how often a rejected NonAdminSchedule is re-validated. A
// rejection can be transient (for example a NABSL that is still provisioning), and those
// dependencies are not watched, so the reconcile must retry rather than terminate.
const scheduleRejectRequeueInterval = time.Minute

// NonAdminScheduleReconciler reconciles a NonAdminSchedule with a backing
// Velero Schedule in the OADP namespace.
type NonAdminScheduleReconciler struct {
	client.Client
	// APIReader is an uncached reader used while draining generated Backups on deletion, so a run
	// created just before deletion is visible even if the cache has not caught up yet.
	APIReader          client.Reader
	Scheme             *runtime.Scheme
	EnforcedBackupSpec *velerov1.BackupSpec
	OADPNamespace      string
}

// +kubebuilder:rbac:groups=oadp.openshift.io,resources=nonadminschedules,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=oadp.openshift.io,resources=nonadminschedules/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=oadp.openshift.io,resources=nonadminschedules/finalizers,verbs=update
// +kubebuilder:rbac:groups=velero.io,resources=schedules,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=velero.io,resources=schedules/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=velero.io,resources=backups,verbs=get;list;watch;update;patch

// Reconcile creates one backing Velero Schedule and makes its generated
// Backups available through synchronized NonAdminBackup objects.
func (r *NonAdminScheduleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	nas := &nacv1alpha1.NonAdminSchedule{}
	if err := r.Get(ctx, req.NamespacedName, nas); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !nas.DeletionTimestamp.IsZero() {
		return r.reconcileDeletion(ctx, nas)
	}
	if !controllerutil.ContainsFinalizer(nas, constant.NasFinalizerName) {
		controllerutil.AddFinalizer(nas, constant.NasFinalizerName)
		if err := r.Update(ctx, nas); err != nil {
			return ctrl.Result{}, err
		}
		//nolint:staticcheck // SA1019: keep immediate requeue semantics; RequeueAfter would bypass rate limiting
		return ctrl.Result{Requeue: true}, nil
	}

	if nas.Status.VeleroSchedule == nil || nas.Status.VeleroSchedule.NACUUID == constant.EmptyString {
		nas.Status.VeleroSchedule = &nacv1alpha1.VeleroSchedule{
			NACUUID:   function.GenerateNacObjectUUIDWithMaxLength(nas.Namespace, nas.Name, scheduleNACUUIDMaxLength),
			Namespace: r.OADPNamespace,
		}
		nas.Status.VeleroSchedule.Name = nas.Status.VeleroSchedule.NACUUID
		if err := r.Status().Update(ctx, nas); err != nil {
			return ctrl.Result{}, err
		}
		//nolint:staticcheck // SA1019: keep immediate requeue semantics; RequeueAfter would bypass rate limiting
		return ctrl.Result{Requeue: true}, nil
	}

	template, err := r.scheduleTemplate(ctx, nas)
	if err != nil {
		return r.setRejected(ctx, nas, err)
	}

	veleroSchedule, err := r.reconcileVeleroSchedule(ctx, nas, template)
	if err != nil {
		return ctrl.Result{}, err
	}

	if nas.Spec.SkipImmediately {
		// Velero resets its copy after processing this edge-trigger. Reset the
		// tenant object at submission time so subsequent reconciliations do not
		// repeatedly request skipped runs.
		nas.Spec.SkipImmediately = false
		if err = r.Update(ctx, nas); err != nil {
			return ctrl.Result{}, err
		}
	}

	backups, err := r.syncGeneratedBackups(ctx, nas, veleroSchedule)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.updateStatus(ctx, nas, veleroSchedule, backups); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (r *NonAdminScheduleReconciler) reconcileDeletion(ctx context.Context, nas *nacv1alpha1.NonAdminSchedule) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(nas, constant.NasFinalizerName) {
		return ctrl.Result{}, nil
	}

	if nas.Status.VeleroSchedule != nil && nas.Status.VeleroSchedule.Name != constant.EmptyString {
		veleroSchedule := &velerov1.Schedule{}
		err := r.Get(ctx, types.NamespacedName{Namespace: r.OADPNamespace, Name: nas.Status.VeleroSchedule.Name}, veleroSchedule)
		if err == nil {
			// Only delete a backing Schedule this NonAdminSchedule owns, matching the ownership check
			// the create/update and pause paths perform. If it is not ours, fall through and just
			// remove the finalizer.
			if veleroSchedule.Labels[constant.NasOriginNACUUIDLabel] == nas.Status.VeleroSchedule.NACUUID {
				if err = r.Delete(ctx, veleroSchedule); err != nil {
					return ctrl.Result{}, err
				}
				//nolint:staticcheck // SA1019: keep immediate requeue semantics; RequeueAfter would bypass rate limiting
				return ctrl.Result{Requeue: true}, nil
			}
		} else if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}

	// The backing Schedule is gone, so Velero creates no further runs. Drain any already generated
	// Backups into child NonAdminBackups before removing the finalizer, so a run created just before
	// deletion stays accessible through NAB and NAR. The backing Schedule does not own the generated
	// Backups through owner references, so removing it retains existing backups.
	if err := r.drainGeneratedBackups(ctx, nas); err != nil {
		return ctrl.Result{}, err
	}

	controllerutil.RemoveFinalizer(nas, constant.NasFinalizerName)
	return ctrl.Result{}, r.Update(ctx, nas)
}

// drainGeneratedBackups ensures every already generated Backup for this schedule has a child
// NonAdminBackup. It uses the uncached reader so a run created just before deletion is not missed.
func (r *NonAdminScheduleReconciler) drainGeneratedBackups(ctx context.Context, nas *nacv1alpha1.NonAdminSchedule) error {
	if nas.Status.VeleroSchedule == nil || nas.Status.VeleroSchedule.NACUUID == constant.EmptyString {
		return nil
	}
	backupList := &velerov1.BackupList{}
	if err := r.APIReader.List(ctx, backupList, client.InNamespace(r.OADPNamespace), client.MatchingLabels{
		velerov1.ScheduleNameLabel:     nas.Status.VeleroSchedule.Name,
		constant.NasOriginNACUUIDLabel: nas.Status.VeleroSchedule.NACUUID,
	}); err != nil {
		return err
	}
	for index := range backupList.Items {
		backup := &backupList.Items[index]
		if backup.Annotations[constant.NasOriginNamespaceAnnotation] != nas.Namespace ||
			backup.Annotations[constant.NasOriginNameAnnotation] != nas.Name {
			continue
		}
		if err := r.syncGeneratedBackup(ctx, nas, backup); err != nil {
			return err
		}
	}
	return nil
}

// pauseBackingSchedule pauses the Velero Schedule owned by this NonAdminSchedule, if one exists. It
// is used when a schedule is rejected so the backing Schedule stops running a now-disallowed
// template instead of continuing with stale configuration.
func (r *NonAdminScheduleReconciler) pauseBackingSchedule(ctx context.Context, nas *nacv1alpha1.NonAdminSchedule) error {
	if nas.Status.VeleroSchedule == nil || nas.Status.VeleroSchedule.Name == constant.EmptyString {
		return nil
	}
	veleroSchedule := &velerov1.Schedule{}
	err := r.Get(ctx, types.NamespacedName{Namespace: r.OADPNamespace, Name: nas.Status.VeleroSchedule.Name}, veleroSchedule)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if veleroSchedule.Labels[constant.NasOriginNACUUIDLabel] != nas.Status.VeleroSchedule.NACUUID {
		return nil
	}
	if veleroSchedule.Spec.Paused {
		return nil
	}
	veleroSchedule.Spec.Paused = true
	return r.Update(ctx, veleroSchedule)
}

func (r *NonAdminScheduleReconciler) scheduleTemplate(ctx context.Context, nas *nacv1alpha1.NonAdminSchedule) (*velerov1.BackupSpec, error) {
	if nas.Spec.Template.BackupSpec == nil {
		return nil, errors.New("NonAdminSchedule spec.template.backupSpec is not set")
	}
	if _, err := cron.ParseStandard(nas.Spec.Schedule); err != nil {
		return nil, fmt.Errorf("NonAdminSchedule spec.schedule is invalid: %w", err)
	}

	validationNAB := &nacv1alpha1.NonAdminBackup{
		ObjectMeta: metav1.ObjectMeta{Namespace: nas.Namespace},
		Spec: nacv1alpha1.NonAdminBackupSpec{
			BackupSpec: nas.Spec.Template.BackupSpec,
		},
	}
	enforced := r.EnforcedBackupSpec
	if enforced == nil {
		enforced = &velerov1.BackupSpec{}
	}
	if err := function.ValidateBackupSpec(ctx, r.Client, r.OADPNamespace, validationNAB, enforced); err != nil {
		return nil, err
	}

	template := nas.Spec.Template.BackupSpec.DeepCopy()
	enforcedValue := reflect.ValueOf(enforced).Elem()
	templateValue := reflect.ValueOf(template).Elem()
	for index := range enforcedValue.NumField() {
		enforcedField := enforcedValue.Field(index)
		templateField := templateValue.Field(index)
		if !enforcedField.IsZero() && templateField.IsZero() {
			templateField.Set(enforcedField)
		}
	}

	template.IncludedNamespaces = []string{nas.Namespace}
	if template.StorageLocation != constant.EmptyString {
		nabsl := &nacv1alpha1.NonAdminBackupStorageLocation{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: nas.Namespace, Name: template.StorageLocation}, nabsl); err != nil {
			return nil, err
		}
		// The storage location can be an enforced value merged above, which ValidateBackupSpec did
		// not check, so guard against a NABSL that has not been reconciled yet instead of
		// dereferencing a nil status. The rejection path pauses and requeues, so the schedule
		// recovers once the NABSL becomes ready.
		if nabsl.Status.VeleroBackupStorageLocation == nil || nabsl.Status.VeleroBackupStorageLocation.Name == constant.EmptyString {
			return nil, fmt.Errorf("NonAdminBackupStorageLocation %q is not ready: no backing VeleroBackupStorageLocation yet", template.StorageLocation)
		}
		template.StorageLocation = nabsl.Status.VeleroBackupStorageLocation.Name
	}

	hasNewResourceFilters := len(template.IncludedClusterScopedResources) > 0 ||
		len(template.ExcludedClusterScopedResources) > 0 ||
		len(template.IncludedNamespaceScopedResources) > 0 ||
		len(template.ExcludedNamespaceScopedResources) > 0
	if hasNewResourceFilters {
		if !slices.Contains(template.ExcludedNamespaceScopedResources, constant.WildcardString) {
			template.ExcludedNamespaceScopedResources = append(template.ExcludedNamespaceScopedResources, alwaysExcludedNamespacedResources...)
		}
		if !slices.Contains(template.ExcludedClusterScopedResources, constant.WildcardString) {
			template.ExcludedClusterScopedResources = append(template.ExcludedClusterScopedResources, alwaysExcludedClusterResources...)
		}
	} else if !slices.Contains(template.ExcludedResources, constant.WildcardString) {
		template.ExcludedResources = append(template.ExcludedResources, alwaysExcludedNamespacedResources...)
		template.ExcludedResources = append(template.ExcludedResources, alwaysExcludedClusterResources...)
	}

	// NAC owns the labels Velero copies onto generated Backups. The NonAdminSchedule API exposes
	// the full Velero BackupSpec, which embeds Metadata, so a tenant could otherwise set template
	// metadata labels that Velero would copy onto generated Backups in place of the backing
	// Schedule's NAC owned labels. Clear the template metadata so Velero always inherits the
	// Schedule labels, which the synchronizer, garbage collector, and reaper rely on to identify
	// schedule generated backups.
	template.Metadata = velerov1.Metadata{}

	return template, nil
}

func (r *NonAdminScheduleReconciler) reconcileVeleroSchedule(ctx context.Context, nas *nacv1alpha1.NonAdminSchedule, template *velerov1.BackupSpec) (*velerov1.Schedule, error) {
	ref := nas.Status.VeleroSchedule
	veleroSchedule := &velerov1.Schedule{}
	err := r.Get(ctx, types.NamespacedName{Namespace: r.OADPNamespace, Name: ref.Name}, veleroSchedule)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}

	desiredSpec := velerov1.ScheduleSpec{
		Schedule: nas.Spec.Schedule,
		Template: *template,
		Paused:   nas.Spec.Paused,
	}
	if nas.Spec.SkipImmediately {
		// Preserve an already submitted request until Velero clears it. If NAS
		// immediately wrote false after submission, it could cancel the skip
		// before the Velero Schedule controller observed it.
		desiredSpec.SkipImmediately = &nas.Spec.SkipImmediately
	} else if !apierrors.IsNotFound(err) {
		desiredSpec.SkipImmediately = veleroSchedule.Spec.SkipImmediately
	}
	if apierrors.IsNotFound(err) {
		veleroSchedule = &velerov1.Schedule{
			ObjectMeta: metav1.ObjectMeta{
				Name:        ref.Name,
				Namespace:   r.OADPNamespace,
				Labels:      function.GetNonAdminLabels(),
				Annotations: scheduleAnnotations(nas),
			},
			Spec: desiredSpec,
		}
		veleroSchedule.Labels[constant.NasOriginNACUUIDLabel] = ref.NACUUID
		if err := r.Create(ctx, veleroSchedule); err != nil {
			return nil, err
		}
		return veleroSchedule, nil
	}

	if veleroSchedule.Labels[constant.NasOriginNACUUIDLabel] != ref.NACUUID ||
		veleroSchedule.Annotations[constant.NasOriginNamespaceAnnotation] != nas.Namespace ||
		veleroSchedule.Annotations[constant.NasOriginNameAnnotation] != nas.Name {
		return nil, errors.New("related Velero Schedule does not point to NonAdminSchedule")
	}
	updated := false
	if !reflect.DeepEqual(veleroSchedule.Spec, desiredSpec) {
		veleroSchedule.Spec = desiredSpec
		updated = true
	}
	storageLocation := nas.Spec.Template.BackupSpec.StorageLocation
	if storageLocation == constant.EmptyString {
		if _, found := veleroSchedule.Annotations[constant.NasOriginStorageLocationAnnotation]; found {
			delete(veleroSchedule.Annotations, constant.NasOriginStorageLocationAnnotation)
			updated = true
		}
	} else if veleroSchedule.Annotations[constant.NasOriginStorageLocationAnnotation] != storageLocation {
		veleroSchedule.Annotations[constant.NasOriginStorageLocationAnnotation] = storageLocation
		updated = true
	}
	if updated {
		if err := r.Update(ctx, veleroSchedule); err != nil {
			return nil, err
		}
	}
	return veleroSchedule, nil
}

func (r *NonAdminScheduleReconciler) syncGeneratedBackups(ctx context.Context, nas *nacv1alpha1.NonAdminSchedule, veleroSchedule *velerov1.Schedule) ([]velerov1.Backup, error) {
	backupList := &velerov1.BackupList{}
	if err := r.List(ctx, backupList, client.InNamespace(r.OADPNamespace), client.MatchingLabels{
		velerov1.ScheduleNameLabel:     veleroSchedule.Name,
		constant.NasOriginNACUUIDLabel: refNACUUID(nas),
	}); err != nil {
		return nil, err
	}

	for index := range backupList.Items {
		backup := &backupList.Items[index]
		if backup.Annotations[constant.NasOriginNamespaceAnnotation] != nas.Namespace ||
			backup.Annotations[constant.NasOriginNameAnnotation] != nas.Name {
			continue
		}
		if err := r.syncGeneratedBackup(ctx, nas, backup); err != nil {
			return nil, err
		}
	}
	if err := r.deleteExpiredGeneratedBackups(ctx, nas, backupList.Items); err != nil {
		return nil, err
	}
	return backupList.Items, nil
}

// deleteExpiredGeneratedBackups removes only child NABs that NAC previously
// synchronized and whose backing Velero Backup is no longer retained. The
// status UUID is controller-written and prevents tenant-created NABs with a
// matching label from being deleted by this cleanup path.
func (r *NonAdminScheduleReconciler) deleteExpiredGeneratedBackups(ctx context.Context, nas *nacv1alpha1.NonAdminSchedule, backups []velerov1.Backup) error {
	retainedBackups := make(map[string]struct{}, len(backups))
	for _, backup := range backups {
		retainedBackups[backup.Name] = struct{}{}
	}

	children := &nacv1alpha1.NonAdminBackupList{}
	if err := r.List(ctx, children, client.InNamespace(nas.Namespace), client.MatchingLabels{
		constant.NasOriginNACUUIDLabel: refNACUUID(nas),
	}); err != nil {
		return err
	}
	for index := range children.Items {
		child := &children.Items[index]
		backupName := child.Labels[constant.NabSyncLabel]
		if _, retained := retainedBackups[backupName]; retained || !isGeneratedScheduleChild(child, backupName) {
			continue
		}
		if child.DeletionTimestamp.IsZero() {
			// Confirm with an uncached read that the backing Backup is really gone before deleting
			// the child, so a cache miss cannot reap a child whose Backup still exists (which would
			// also delete the live backing Backup through the NAB deletion path). This mirrors the
			// confirmation the NAB-side reap performs.
			absent, err := r.backingBackupAbsent(ctx, backupName)
			if err != nil {
				return err
			}
			if !absent {
				continue
			}
			if err := r.Delete(ctx, child); err != nil {
				return err
			}
		}
	}
	return nil
}

// backingBackupAbsent confirms via the uncached reader that no generated Velero Backup with the
// given per-run NACUUID remains in the OADP namespace.
func (r *NonAdminScheduleReconciler) backingBackupAbsent(ctx context.Context, backupNACUUID string) (bool, error) {
	backups := &velerov1.BackupList{}
	if err := r.APIReader.List(ctx, backups, client.InNamespace(r.OADPNamespace), client.MatchingLabels{
		constant.NabOriginNACUUIDLabel: backupNACUUID,
	}); err != nil {
		return false, err
	}
	return len(backups.Items) == 0, nil
}

func isGeneratedScheduleChild(child *nacv1alpha1.NonAdminBackup, backupName string) bool {
	return backupName != constant.EmptyString &&
		child.Name == backupName &&
		child.Status.VeleroBackup != nil &&
		child.Status.VeleroBackup.NACUUID == backupName
}

func (r *NonAdminScheduleReconciler) syncGeneratedBackup(ctx context.Context, nas *nacv1alpha1.NonAdminSchedule, backup *velerov1.Backup) error {
	original := backup.DeepCopy()
	if backup.Labels == nil {
		backup.Labels = map[string]string{}
	}
	if value, exists := backup.Labels[constant.NabOriginNACUUIDLabel]; exists && value != backup.Name {
		return fmt.Errorf("generated Velero Backup %s has an unexpected NACUUID", backup.Name)
	}
	backup.Labels[constant.NabOriginNACUUIDLabel] = backup.Name
	if backup.Annotations == nil {
		backup.Annotations = map[string]string{}
	}
	backup.Annotations[constant.NabOriginNamespaceAnnotation] = nas.Namespace
	backup.Annotations[constant.NabOriginNameAnnotation] = backup.Name
	if !reflect.DeepEqual(original.Labels, backup.Labels) || !reflect.DeepEqual(original.Annotations, backup.Annotations) {
		if err := r.Patch(ctx, backup, client.MergeFrom(original)); err != nil {
			return err
		}
	}

	child := &nacv1alpha1.NonAdminBackup{}
	err := r.Get(ctx, types.NamespacedName{Namespace: nas.Namespace, Name: backup.Name}, child)
	if err == nil {
		if child.Labels[constant.NabSyncLabel] != backup.Name {
			// A NonAdminBackup already occupies this generated backup's name but was not created by
			// this schedule sync (for example a tenant created one at the predictable generated
			// name). Skip this run's child instead of returning an error, which would abort the
			// whole sync loop and wedge the schedule for every later run.
			log.FromContext(ctx).Info("skipping schedule child: name already used by a non-synced NonAdminBackup",
				constant.NamespaceString, nas.Namespace, constant.NameString, backup.Name)
			return nil
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	childSpec := backup.Spec.DeepCopy()
	// Restore the tenant-facing NABSL name so existing NAB consumers, such as
	// NonAdminDownloadRequest, continue to resolve the storage location. When the tenant did not
	// set a storage location (the backup uses the default BSL), the annotation is absent and the
	// child keeps no explicit storage location, matching the default BSL behavior.
	childSpec.StorageLocation = backup.Annotations[constant.NasOriginStorageLocationAnnotation]
	child = &nacv1alpha1.NonAdminBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      backup.Name,
			Namespace: nas.Namespace,
			Labels: map[string]string{
				constant.NabSyncLabel:          backup.Name,
				constant.NasOriginNACUUIDLabel: refNACUUID(nas),
			},
		},
		Spec: nacv1alpha1.NonAdminBackupSpec{BackupSpec: childSpec},
	}
	return r.Create(ctx, child)
}

func (r *NonAdminScheduleReconciler) updateStatus(ctx context.Context, nas *nacv1alpha1.NonAdminSchedule, veleroSchedule *velerov1.Schedule, backups []velerov1.Backup) error {
	previous := nas.DeepCopy()
	if nas.Status.VeleroSchedule == nil {
		nas.Status.VeleroSchedule = &nacv1alpha1.VeleroSchedule{}
	}
	nas.Status.VeleroSchedule.Name = veleroSchedule.Name
	nas.Status.VeleroSchedule.Namespace = veleroSchedule.Namespace
	nas.Status.VeleroSchedule.Status = veleroSchedule.Status.DeepCopy()
	nas.Status.Phase = nacv1alpha1.NonAdminPhaseCreated
	meta.SetStatusCondition(&nas.Status.Conditions, metav1.Condition{
		Type:    string(nacv1alpha1.NonAdminConditionAccepted),
		Status:  metav1.ConditionTrue,
		Reason:  "ScheduleAccepted",
		Message: "schedule accepted",
	})

	slices.SortFunc(backups, func(a, b velerov1.Backup) int {
		return b.CreationTimestamp.Compare(a.CreationTimestamp.Time)
	})
	nas.Status.RecentBackups = nil
	for index, backup := range backups {
		if index == nonAdminScheduleHistoryLimit {
			break
		}
		nas.Status.RecentBackups = append(nas.Status.RecentBackups, scheduledBackupStatus(&backup))
	}
	if len(nas.Status.RecentBackups) > 0 {
		last := nas.Status.RecentBackups[0]
		nas.Status.LastBackup = &last
	} else {
		nas.Status.LastBackup = nil
	}
	nas.Status.NextRun = nextRun(veleroSchedule)

	if reflect.DeepEqual(previous.Status, nas.Status) {
		return nil
	}
	return r.Status().Update(ctx, nas)
}

func (r *NonAdminScheduleReconciler) setRejected(ctx context.Context, nas *nacv1alpha1.NonAdminSchedule, cause error) (ctrl.Result, error) {
	// Pause the owned backing Schedule so it stops running a now-disallowed template while the
	// NonAdminSchedule is rejected (for example after an administrator tightens the enforced spec).
	if err := r.pauseBackingSchedule(ctx, nas); err != nil {
		return ctrl.Result{}, err
	}
	previous := nas.DeepCopy()
	nas.Status.Phase = nacv1alpha1.NonAdminPhaseBackingOff
	meta.SetStatusCondition(&nas.Status.Conditions, metav1.Condition{
		Type:    string(nacv1alpha1.NonAdminConditionAccepted),
		Status:  metav1.ConditionFalse,
		Reason:  "InvalidScheduleSpec",
		Message: cause.Error(),
	})
	if !reflect.DeepEqual(previous.Status, nas.Status) {
		if err := r.Status().Update(ctx, nas); err != nil {
			return ctrl.Result{}, err
		}
	}
	// Requeue rather than terminating: the rejection may be transient (for example a NABSL that is
	// still provisioning), and that dependency is not watched. A tenant spec fix bumps the
	// generation and reconciles immediately regardless.
	return ctrl.Result{RequeueAfter: scheduleRejectRequeueInterval}, nil
}

func scheduleAnnotations(nas *nacv1alpha1.NonAdminSchedule) map[string]string {
	annotations := map[string]string{
		constant.NasOriginNamespaceAnnotation: nas.Namespace,
		constant.NasOriginNameAnnotation:      nas.Name,
	}
	if nas.Spec.Template.BackupSpec.StorageLocation != constant.EmptyString {
		annotations[constant.NasOriginStorageLocationAnnotation] = nas.Spec.Template.BackupSpec.StorageLocation
	}
	return annotations
}

func refNACUUID(nas *nacv1alpha1.NonAdminSchedule) string {
	if nas.Status.VeleroSchedule == nil {
		return constant.EmptyString
	}
	return nas.Status.VeleroSchedule.NACUUID
}

func scheduledBackupStatus(backup *velerov1.Backup) nacv1alpha1.NonAdminScheduledBackup {
	return nacv1alpha1.NonAdminScheduledBackup{
		Name:                backup.Name,
		VeleroBackupName:    backup.Name,
		Phase:               backup.Status.Phase,
		StartTimestamp:      backup.Status.StartTimestamp,
		CompletionTimestamp: backup.Status.CompletionTimestamp,
		Expiration:          backup.Status.Expiration,
	}
}

func nextRun(veleroSchedule *velerov1.Schedule) *metav1.Time {
	cronSchedule, err := cron.ParseStandard(veleroSchedule.Spec.Schedule)
	if err != nil {
		return nil
	}
	lastRun := veleroSchedule.CreationTimestamp.Time
	if veleroSchedule.Status.LastBackup != nil {
		lastRun = veleroSchedule.Status.LastBackup.Time
	}
	if veleroSchedule.Status.LastSkipped != nil && veleroSchedule.Status.LastSkipped.After(lastRun) {
		lastRun = veleroSchedule.Status.LastSkipped.Time
	}
	return &metav1.Time{Time: cronSchedule.Next(lastRun)}
}

// nonAdminSchedulePredicate reconciles on spec (generation) changes and on deletion requests.
// Deleting a NonAdminSchedule that carries a finalizer sets only deletionTimestamp, which does not
// bump the generation, so a generation-only predicate would drop that update and leave the
// finalizer and the backing Schedule in place until some unrelated event fired.
type nonAdminSchedulePredicate struct {
	ctrlpredicate.Funcs
}

func (nonAdminSchedulePredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	if !e.ObjectNew.GetDeletionTimestamp().IsZero() {
		return true
	}
	return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
}

// SetupWithManager registers the NAS controller and maps backing Velero object
// events to the tenant-owned NAS identified by NAC annotations.
func (r *NonAdminScheduleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&nacv1alpha1.NonAdminSchedule{}, builder.WithPredicates(nonAdminSchedulePredicate{})).
		Watches(&velerov1.Schedule{}, ctrlhandler.EnqueueRequestsFromMapFunc(nonAdminScheduleRequest), builder.WithPredicates(ctrlpredicate.ResourceVersionChangedPredicate{})).
		Watches(&velerov1.Backup{}, ctrlhandler.EnqueueRequestsFromMapFunc(nonAdminScheduleRequest), builder.WithPredicates(ctrlpredicate.ResourceVersionChangedPredicate{})).
		Complete(r)
}

func nonAdminScheduleRequest(_ context.Context, object client.Object) []reconcile.Request {
	annotations := object.GetAnnotations()
	name := annotations[constant.NasOriginNameAnnotation]
	namespace := annotations[constant.NasOriginNamespaceAnnotation]
	if name == constant.EmptyString || namespace == constant.EmptyString {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: namespace}}}
}
