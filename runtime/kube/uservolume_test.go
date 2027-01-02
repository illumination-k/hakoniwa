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
	config.WorkspaceBacking = BackingUserVolume
	config.UserVolumeStorageClass = "shared"
	config.UserVolumeSize = resource.MustParse("5Gi")
	return config
}

// Everything but the workspace has to be as with an ephemeral one.
func TestUserVolumePod(t *testing.T) {
	t.Parallel()
	want := testConfig().withDefaults().pod(testSpec())
	workspace := slices.IndexFunc(want.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == "workspace" })
	want.Spec.Volumes[workspace] = corev1.Volume{Name: "workspace", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "hk-user-acme"}}
	container := &want.Spec.Containers[0]
	mount := slices.IndexFunc(container.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "workspace" })
	container.VolumeMounts[mount].SubPath = "sessions/" + testSpec().SessionKey
	container.Env = append(container.Env, corev1.EnvVar{Name: "HK_WORKSPACE_REUSED", Value: "true"})
	if got := userVolumeConfig().withDefaults().pod(testSpec()); !reflect.DeepEqual(got, want) {
		t.Errorf("pod = %+v, want %+v", got, want)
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

	config := userVolumeConfig()
	config.InstanceID = "another"
	r, err = New(client, config)
	must(t, err)
	if err := r.ensureUserVolume(t.Context(), "acme"); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Errorf("error = %v, want the volume of another instance to be refused", err)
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

func TestInvalidBacking(t *testing.T) {
	t.Parallel()
	unknown, noClass := testConfig(), userVolumeConfig()
	unknown.WorkspaceBacking = "tape"
	noClass.UserVolumeStorageClass = ""
	for _, config := range []Config{unknown, noClass} {
		if _, err := New(fake.NewClientset(), config); err == nil {
			t.Errorf("accepted backing %q with class %q", config.WorkspaceBacking, config.UserVolumeStorageClass)
		}
	}
}
