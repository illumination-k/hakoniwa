package kube

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func userVolumeConfig() Config {
	config := testConfig()
	config.SharedVolume = true
	config.UserVolumeStorageClass = "shared"
	config.UserVolumeSize = resource.MustParse("5Gi")
	return config
}

// Nothing else about the Pod may change, above all not the workspace. The golden
// file has the Pod without the volume, which has no fsGroupChangePolicy.
func TestSharedMounts(t *testing.T) {
	t.Parallel()
	want := testConfig().withDefaults().pod(testSpec())
	want.Spec.Volumes = append(want.Spec.Volumes, corev1.Volume{
		Name:                  "shared",
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "hk-user-acme"},
	})
	want.Spec.SecurityContext.FSGroupChangePolicy = new(corev1.FSGroupChangeOnRootMismatch)
	container := &want.Spec.Containers[0]
	container.VolumeMounts = append(
		container.VolumeMounts,
		corev1.VolumeMount{Name: "shared", MountPath: "/shared/user", SubPath: "user-shared", ReadOnly: true},
		corev1.VolumeMount{Name: "shared", MountPath: "/shared/session", SubPath: "sessions/" + testSpec().SessionKey + "/inc1/shared"},
	)
	got := userVolumeConfig().withDefaults().pod(testSpec())
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pod = %+v, want %+v", got, want)
	}
	if ref, err := newRef(got); err != nil || ref.SharedSubPath != "sessions/"+testSpec().SessionKey+"/inc1/shared" {
		t.Errorf("ref = %+v, %v", ref, err)
	}
	// Checkpoints have everything below the workspace.
	for _, mount := range got.Spec.Containers[0].VolumeMounts {
		if mount.Name != "workspace" && strings.HasPrefix(mount.MountPath+"/", workspaceDir+"/") {
			t.Errorf("%s is in the workspace", mount.MountPath)
		}
	}
}

// Without the switch, the other settings change nothing.
func TestSharedVolumeIsOff(t *testing.T) {
	t.Parallel()
	config := userVolumeConfig()
	config.SharedVolume = false
	if got, want := config.withDefaults().pod(testSpec()), testConfig().withDefaults().pod(testSpec()); !reflect.DeepEqual(got, want) {
		t.Errorf("pod = %+v, want %+v", got, want)
	}
	// Without an agent to answer, this creates the Pod and fails.
	r, client := cluster(t, func(pod *corev1.Pod) { pod.Status.Phase = corev1.PodFailed })
	if _, err := r.CreateSandbox(t.Context(), testSpec()); err == nil {
		t.Error("a failed pod counts as a sandbox")
	}
	for _, action := range client.Actions() {
		if action.GetResource().Resource != "pods" {
			t.Errorf("%s of %s", action.GetVerb(), action.GetResource().Resource)
		}
	}
}

func TestEnsureUserVolume(t *testing.T) {
	t.Parallel()
	client := fake.NewClientset()
	r, err := New(client, userVolumeConfig())
	must(t, err)
	for range 2 {
		must(t, r.ensureUserVolume(t.Context(), "acme"))
	}
	must(t, r.ensureUserVolume(t.Context(), "other"))
	claims, err := client.CoreV1().PersistentVolumeClaims("sandboxes").List(t.Context(), metav1.ListOptions{})
	must(t, err)
	if len(claims.Items) != 2 || claims.Items[0].Name != "hk-user-acme" || claims.Items[1].Name != "hk-user-other" {
		t.Fatalf("claims = %+v, want one for each namespace", claims.Items)
	}
	spec := claims.Items[0].Spec
	if !slices.Equal(spec.AccessModes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}) ||
		*spec.StorageClassName != "shared" || spec.Resources.Requests.Storage().String() != "5Gi" {
		t.Errorf("spec = %+v", spec)
	}

	// The setting is only for new claims.
	config := userVolumeConfig()
	config.UserVolumeSize = resource.MustParse("9Gi")
	r, err = New(client, config)
	must(t, err)
	must(t, r.ensureUserVolume(t.Context(), "acme"))
}

func TestUnusableUserVolume(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(*corev1.PersistentVolumeClaim)
		want   string
	}{
		"other instance": {func(c *corev1.PersistentVolumeClaim) { c.Labels[LabelInstance] = "another" }, `belongs to instance "another"`},
		"not ours":       {func(c *corev1.PersistentVolumeClaim) { c.Labels = nil }, `belongs to instance ""`},
		"being deleted": {func(c *corev1.PersistentVolumeClaim) {
			c.DeletionTimestamp = new(metav1.Now())
			c.Finalizers = []string{"kubernetes.io/pvc-protection"}
		}, "being deleted"},
		"lost":  {func(c *corev1.PersistentVolumeClaim) { c.Status.Phase = corev1.ClaimLost }, "lost its volume"},
		"block": {func(c *corev1.PersistentVolumeClaim) { c.Spec.VolumeMode = new(corev1.PersistentVolumeBlock) }, "volume mode is Block"},
		"access mode": {func(c *corev1.PersistentVolumeClaim) {
			c.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
		}, "access modes are [ReadWriteOnce]"},
		"other class": {func(c *corev1.PersistentVolumeClaim) { c.Spec.StorageClassName = new("slow") }, `storage class is "slow"`},
		"no class":    {func(c *corev1.PersistentVolumeClaim) { c.Spec.StorageClassName = nil }, `storage class is ""`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			claim := userVolumeConfig().withDefaults().userVolume("acme")
			claim.Namespace = "sandboxes"
			test.change(claim)
			client := fake.NewClientset(claim)
			r, err := New(client, userVolumeConfig())
			must(t, err)
			if _, err := r.CreateSandbox(t.Context(), testSpec()); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("error = %v, want %q", err, test.want)
			}
			if pods, err := client.CoreV1().Pods("sandboxes").List(t.Context(), metav1.ListOptions{}); err != nil || len(pods.Items) != 0 {
				t.Errorf("pods = %v, %v, want none", pods, err)
			}
		})
	}
}

// A claim may still wait for its first Pod, and the API server fills in the mode.
func TestUsableUserVolume(t *testing.T) {
	t.Parallel()
	for _, phase := range []corev1.PersistentVolumeClaimPhase{corev1.ClaimPending, corev1.ClaimBound} {
		config := userVolumeConfig().withDefaults()
		claim := config.userVolume("acme")
		claim.Spec.VolumeMode = new(corev1.PersistentVolumeFilesystem)
		claim.Status.Phase = phase
		if err := config.checkUserVolume(claim); err != nil {
			t.Errorf("%s: %v", phase, err)
		}
	}
}

// Two sessions of a namespace may start at the same time.
func TestEnsureUserVolumeRace(t *testing.T) {
	t.Parallel()
	claims := schema.GroupResource{Resource: "persistentvolumeclaims"}
	client := fake.NewClientset()
	client.PrependReactor("create", "persistentvolumeclaims", func(action clienttesting.Action) (bool, runtime.Object, error) {
		must(t, client.Tracker().Create(action.GetResource(), action.(clienttesting.CreateAction).GetObject(), action.GetNamespace()))
		return true, nil, apierrors.NewAlreadyExists(claims, "hk-user-acme")
	})
	r, err := New(client, userVolumeConfig())
	must(t, err)
	must(t, r.ensureUserVolume(t.Context(), "acme"))
}

func TestCreateNeedsTheUserVolume(t *testing.T) {
	t.Parallel()
	client := fake.NewClientset()
	client.PrependReactor("create", "persistentvolumeclaims", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New("etcd"))
	})
	r, err := New(client, userVolumeConfig())
	must(t, err)
	if _, err := r.CreateSandbox(t.Context(), testSpec()); err == nil || !strings.Contains(err.Error(), "hk-user-acme") {
		t.Errorf("error = %v, want it to mention the volume", err)
	}
	if pods, err := client.CoreV1().Pods("sandboxes").List(t.Context(), metav1.ListOptions{}); err != nil || len(pods.Items) != 0 {
		t.Errorf("pods = %v, %v, want none", pods, err)
	}
}

// Otherwise all incarnations would share a directory.
func TestSharedVolumeNeedsTheIncarnation(t *testing.T) {
	t.Parallel()
	client := fake.NewClientset()
	r, err := New(client, userVolumeConfig())
	must(t, err)
	spec := testSpec()
	spec.Incarnation = ""
	if _, err := r.CreateSandbox(t.Context(), spec); err == nil || len(client.Actions()) != 0 {
		t.Errorf("error = %v after %v, want a refusal at once", err, client.Actions())
	}
}

func TestSharedVolumeNeedsAClass(t *testing.T) {
	t.Parallel()
	config := userVolumeConfig()
	config.UserVolumeStorageClass = ""
	if _, err := New(fake.NewClientset(), config); err == nil {
		t.Error("accepted a shared volume without a storage class")
	}
}
