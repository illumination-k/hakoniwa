package kube

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

func janitorSpec() hakoniwa.JanitorSpec {
	return hakoniwa.JanitorSpec{Namespace: "acme", Name: hakoniwa.JanitorName("acme"), Epoch: 1, Token: "test-token", SnapshotBytes: 2 << 30, SubPaths: []string{
		hakoniwa.SharedSubPath(testSpec().SessionKey, testSpec().Incarnation),
		hakoniwa.SharedSubPath(testSpec().SessionKey, "inc2"),
	}}
}

func TestJanitorPodGolden(t *testing.T) {
	t.Parallel()
	got, err := yaml.Marshal(userVolumeConfig().withDefaults().janitorPod(janitorSpec()))
	must(t, err)
	golden := filepath.Join("testdata", "janitor.yaml")
	if *update {
		must(t, os.WriteFile(golden, got, 0o600))
	}
	want, err := os.ReadFile(golden) //nolint:gosec // found in this repository
	must(t, err)
	gotJSON, err := yaml.YAMLToJSON(got)
	must(t, err)
	wantJSON, err := yaml.YAMLToJSON(want)
	must(t, err)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("pod differs from %s; got:\n%s", golden, got)
	}
}

// These hold whatever the golden file says.
func TestJanitorPodInvariants(t *testing.T) {
	t.Parallel()
	config := userVolumeConfig()
	config.RuntimeClassName = "kata"
	pod := config.withDefaults().janitorPod(janitorSpec())
	if _, ok := pod.Labels[LabelSessionKey]; ok || pod.Labels[LabelRole] != RoleJanitor || pod.Labels[LabelInstance] != "test" {
		t.Errorf("labels = %v", pod.Labels)
	}
	if name := pod.Spec.RuntimeClassName; name == nil || *name != "kata" {
		t.Errorf("runtime class = %v", name)
	}
	// It has the directories to sweep, mounted as in the sandbox, and nothing else.
	var subPaths []string
	for _, mount := range pod.Spec.Containers[0].VolumeMounts {
		if mount.Name == sharedVolume {
			subPaths = append(subPaths, mount.SubPath)
			if mount.MountPath != "/"+mount.SubPath || mount.ReadOnly {
				t.Errorf("mount = %+v", mount)
			}
		}
	}
	if !slices.Equal(subPaths, janitorSpec().SubPaths) {
		t.Errorf("mounts %q of the volume, want %q", subPaths, janitorSpec().SubPaths)
	}
	sandbox := config.withDefaults().pod(testSpec())
	if got := sharedSubPath(sandbox); got != subPaths[0] {
		t.Errorf("the sandbox has %q, the janitor %q", got, subPaths[0])
	}
	// What a sandbox may do with its files, the janitor must be able to undo.
	if !reflect.DeepEqual(pod.Spec.SecurityContext, sandbox.Spec.SecurityContext) ||
		!reflect.DeepEqual(pod.Spec.Containers[0].SecurityContext, sandbox.Spec.Containers[0].SecurityContext) {
		t.Errorf("security = %+v, unlike that of sandboxes", pod.Spec.SecurityContext)
	}
	for _, volume := range pod.Spec.Volumes {
		if volume.EmptyDir != nil && volume.EmptyDir.SizeLimit.Value() < janitorSpec().SnapshotBytes {
			t.Errorf("volume %s has only %s", volume.Name, volume.EmptyDir.SizeLimit)
		}
	}
}

// janitorCluster has a claim, which change can modify.
func janitorCluster(t *testing.T, change func(*corev1.PersistentVolumeClaim)) (*Runtime, *fake.Clientset) {
	t.Helper()
	r, client := cluster(t, func(pod *corev1.Pod) { pod.Status.Phase, pod.Status.PodIP = corev1.PodRunning, "127.0.0.1" })
	r.config = userVolumeConfig().withDefaults()
	claim := r.config.userVolume("acme")
	change(claim)
	_, err := client.CoreV1().PersistentVolumeClaims("sandboxes").Create(t.Context(), claim, metav1.CreateOptions{})
	must(t, err)
	listen(t, r, func(w http.ResponseWriter, req *http.Request) {
		credentials := agentapi.Credentials{Token: "test-token", SessionKey: hakoniwa.JanitorName("acme"), Epoch: 1}
		if req.URL.Path != "/status" || !credentials.Verify(req.Header) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("{}"))
	})
	return r, client
}

func TestCreateJanitor(t *testing.T) {
	t.Parallel()
	r, client := janitorCluster(t, func(*corev1.PersistentVolumeClaim) {})
	// The one before may take a moment to disappear.
	creations := 0
	client.PrependReactor("create", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		creations++
		return creations == 1, nil, apierrors.NewAlreadyExists(corev1.Resource("pods"), "x")
	})
	ref, err := r.CreateJanitor(t.Context(), janitorSpec())
	must(t, err)
	if ref.Name != hakoniwa.JanitorName("acme") || ref.UID != "uid-1" || ref.Address == "" || ref.SessionKey != "" || creations != 2 {
		t.Errorf("ref = %+v after %d creations", ref, creations)
	}
	// It counts as a sandbox nowhere, and the other way round.
	sandbox := r.config.pod(testSpec())
	_, err = client.CoreV1().Pods("sandboxes").Create(t.Context(), sandbox, metav1.CreateOptions{})
	must(t, err)
	foreign := r.config.janitorPod(janitorSpec())
	foreign.Name, foreign.Labels[LabelInstance] = "foreign", "other"
	_, err = client.CoreV1().Pods("sandboxes").Create(t.Context(), foreign, metav1.CreateOptions{})
	must(t, err)
	sandboxes, err := r.ListSandboxes(t.Context())
	must(t, err)
	if len(sandboxes) != 1 || sandboxes[0].Name != sandbox.Name {
		t.Errorf("sandboxes = %+v", sandboxes)
	}
	janitors, err := r.ListJanitors(t.Context())
	must(t, err)
	if len(janitors) != 1 || janitors[0].Name != ref.Name {
		t.Errorf("janitors = %+v", janitors)
	}
}

func TestJanitorNeedsTheUserVolume(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(*corev1.PersistentVolumeClaim)
		want   string
	}{
		"missing": {func(c *corev1.PersistentVolumeClaim) { c.Name = "other" }, "not found"},
		"lost":    {func(c *corev1.PersistentVolumeClaim) { c.Status.Phase = corev1.ClaimLost }, "lost its volume"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, client := janitorCluster(t, test.change)
			if _, err := r.CreateJanitor(t.Context(), janitorSpec()); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("error = %v, want %q", err, test.want)
			}
			for _, action := range client.Actions() {
				if action.GetVerb() == "create" && action.GetResource().Resource == "pods" {
					t.Error("created a pod")
				}
			}
		})
	}
}

func TestJanitorOfSomebodyElseStays(t *testing.T) {
	t.Parallel()
	r, client := janitorCluster(t, func(*corev1.PersistentVolumeClaim) {})
	client.PrependReactor("create", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewAlreadyExists(corev1.Resource("pods"), "x")
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*pollInterval)
	defer cancel()
	if _, err := r.CreateJanitor(ctx, janitorSpec()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want DeadlineExceeded", err)
	}
}
