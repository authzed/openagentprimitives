package workspace

import (
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/authzed/openagentprimitives/pkg/x/boundedname"
)

// overlayCutDeadlineSeconds bounds a stuck/unschedulable cut so it trips
// JobFailed(DeadlineExceeded) -> the session's WorkspaceOverlayFailed path
// instead of an unbounded silent requeue.
const overlayCutDeadlineSeconds = 900 // 15m

// OverlayCutJobName is the deterministic Job name for cutting a WorkspaceSource
// base into the dst (session workspace) PVC.
//
// Bounded to the 63 bytes a Job name may have (the Job controller stamps the
// name on the Job's pods as a label): dst is "<session>-workspace", so the
// bare concatenation passes that for a session named with 43 or more, and the
// API server then refuses the Job on every reconcile with nothing reported on
// the session.
//
// Shortened by boundedname rather than by boundedJobName, which the snapshot
// Jobs are held to for the names they already have: no overlay Job over 63
// bytes could ever be created, so there is no existing name here to keep, and
// boundedname also gives a valid name when the cut lands on a dot in dst.
func OverlayCutJobName(dst PVCRef) string {
	return boundedname.Shorten("ws-overlay-"+dst.Name, boundedname.LabelValueMaxLength)
}

// BuildOverlayCutJob constructs the one-shot Job that reflink-copies the
// materialized checkout at <base>/<checkoutSubdir> into the dst PVC's root —
// seeding a per-session copy-on-write overlay of a WorkspaceSource. Mirrors
// BuildSnapshotJob's mount shape: base mounted read-only at /base, dst
// read-write at /dst. cp -a --reflink=auto is O(metadata) on CoW-capable
// filesystems, full copy elsewhere. base and dst must colocate (a single pod
// mounts both) — the operator provisions them from a shared storage class.
func BuildOverlayCutJob(cfg CPByPodConfig, base PVCRef, dst PVCRef, checkoutSubdir string) *batchv1.Job {
	ns := cfg.Namespace
	if dst.Namespace != "" {
		ns = dst.Namespace
	}
	// checkoutSubdir is a controlled constant ("tree"), never user input.
	cmd := fmt.Sprintf("set -e; cp -a --reflink=auto /base/%s/. /dst/", checkoutSubdir)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      OverlayCutJobName(dst),
			Labels: map[string]string{
				"app.kubernetes.io/component": "workspace-overlay-cut",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          ptr.To(int32(1)),
			ActiveDeadlineSeconds: ptr.To(int64(overlayCutDeadlineSeconds)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: jobPodMeta("workspace-overlay-cut", nil),
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: cfg.ServiceAccount,
					Containers: []corev1.Container{{
						Name:    "cp",
						Image:   cfg.Image,
						Command: []string{"sh"},
						Args:    []string{"-c", cmd},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "base", MountPath: "/base", ReadOnly: true},
							{Name: "dst", MountPath: "/dst"},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: "base", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: base.Name, ReadOnly: true}}},
						{Name: "dst", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: dst.Name}}},
					},
				},
			},
		},
	}
}
