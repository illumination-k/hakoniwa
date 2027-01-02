package kube

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const sessionID = "Thread-42.Raw"

func testConfig() Config {
	return Config{Namespace: "sandboxes", InstanceID: "test", Image: "sandbox:test", AgentImage: "agent:test"}
}

func testSpec() hakoniwa.SandboxSpec {
	key := hakoniwa.SessionKey("acme", sessionID)
	return hakoniwa.SandboxSpec{
		Namespace:   "acme",
		SessionKey:  key,
		Incarnation: "inc1",
		Epoch:       3,
		Template:    "default",
		Env:         map[string]string{"LANG": "C.UTF-8", "PRICE": "$5 $(HK_POD_TOKEN)"},
		Token:       "test-token",
	}
}

// The whole Pod is compared, so that nothing about it changes unnoticed. Run
// the test with -update after an intended change.
func TestPodGolden(t *testing.T) {
	t.Parallel()
	got, err := yaml.Marshal(testConfig().withDefaults().pod(testSpec()))
	must(t, err)
	golden := filepath.Join("testdata", "pod.yaml")
	if *update {
		must(t, os.WriteFile(golden, got, 0o600))
	}
	want, err := os.ReadFile(golden) //nolint:gosec // found in this repository
	must(t, err)
	// Comparing JSON leaves the layout of the file to the formatter.
	gotJSON, err := yaml.YAMLToJSON(got)
	must(t, err)
	wantJSON, err := yaml.YAMLToJSON(want)
	must(t, err)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("pod differs from %s; got:\n%s", golden, got)
	}
}

// These hold whatever the golden file says.
func TestPodInvariants(t *testing.T) {
	t.Parallel()
	pod := testConfig().withDefaults().pod(testSpec())
	if pod.Spec.RuntimeClassName != nil {
		t.Errorf("runtime class = %q, want none", *pod.Spec.RuntimeClassName)
	}
	if token := pod.Spec.AutomountServiceAccountToken; token == nil || *token {
		t.Error("the service account token is mounted")
	}
	if len(pod.Labels) != 2 || pod.Labels[LabelInstance] != "test" || pod.Labels[LabelSessionKey] != testSpec().SessionKey {
		t.Errorf("labels = %v", pod.Labels)
	}
	encoded, err := json.Marshal(pod)
	must(t, err)
	if strings.Contains(string(encoded), sessionID) {
		t.Error("the pod contains the raw session ID")
	}
	for _, volume := range pod.Spec.Volumes {
		if volume.EmptyDir == nil || volume.EmptyDir.SizeLimit == nil {
			t.Errorf("volume %s is not an emptyDir with a limit", volume.Name)
		}
	}
}

func TestPodConfig(t *testing.T) {
	t.Parallel()
	config := testConfig()
	config.RuntimeClassName = "kata"
	config.CPU = resource.MustParse("250m")
	config.Memory = resource.MustParse("256Mi")
	config.ActiveDeadline = time.Hour
	spec := testSpec()
	spec.Env = map[string]string{"HOME": "/workspace/home"}
	pod := config.withDefaults().pod(spec)
	if name := pod.Spec.RuntimeClassName; name == nil || *name != "kata" {
		t.Errorf("runtime class = %v", name)
	}
	if got := *pod.Spec.ActiveDeadlineSeconds; got != 3600 {
		t.Errorf("active deadline = %d", got)
	}
	container := pod.Spec.Containers[0]
	for _, list := range []corev1.ResourceList{container.Resources.Requests, container.Resources.Limits} {
		if list.Cpu().String() != "250m" || list.Memory().String() != "256Mi" {
			t.Errorf("resources = %v", list)
		}
	}
	if first := container.Env[0]; first.Value != "/workspace/home" {
		t.Errorf("first variable = %v, want HOME from the spec", first)
	}
}

// cluster is a fake API server plus something that acts as the kubelet: get
// changes a Pod before it is returned.
func cluster(t *testing.T, get func(*corev1.Pod)) (*Runtime, *fake.Clientset) {
	t.Helper()
	client := fake.NewClientset()
	client.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		pod := action.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
		pod.UID = "uid-1"
		return false, nil, nil
	})
	if get != nil {
		client.PrependReactor("get", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			object, err := client.Tracker().Get(action.GetResource(), action.GetNamespace(), action.(clienttesting.GetAction).GetName())
			if err != nil {
				return true, nil, err
			}
			pod := object.(*corev1.Pod).DeepCopy()
			get(pod)
			return true, pod, nil
		})
	}
	r, err := New(client, testConfig())
	must(t, err)
	return r, client
}

// listen serves handler and makes r expect agents there.
func listen(t *testing.T, r *Runtime, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	r.port = server.Listener.Addr().(*net.TCPAddr).Port
}

func TestCreateWaitsForTheAgent(t *testing.T) {
	t.Parallel()
	gets, probes := 0, 0
	r, _ := cluster(t, func(pod *corev1.Pod) {
		if gets++; gets > 1 {
			pod.Status.Phase, pod.Status.PodIP = corev1.PodPending, "127.0.0.1"
		}
		if gets > 2 {
			pod.Status.Phase = corev1.PodRunning
		}
	})
	listen(t, r, func(w http.ResponseWriter, req *http.Request) {
		credentials := agentapi.Credentials{Token: testSpec().Token, SessionKey: testSpec().SessionKey, Epoch: testSpec().Epoch}
		if probes++; probes == 1 || req.URL.Path != "/status" || !credentials.Verify(req.Header) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("{}"))
	})
	ref, err := r.CreateSandbox(t.Context(), testSpec())
	must(t, err)
	want := hakoniwa.SandboxRef{
		Namespace:  "acme",
		SessionKey: testSpec().SessionKey,
		Epoch:      3,
		Name:       hakoniwa.PodName(testSpec().SessionKey, 3),
		UID:        "uid-1",
		Address:    "127.0.0.1",
		CreatedAt:  ref.CreatedAt,
	}
	if *ref != want {
		t.Errorf("ref = %+v, want %+v", *ref, want)
	}
	if gets != 4 || probes != 2 {
		t.Errorf("%d gets and %d probes, want 4 and 2", gets, probes)
	}
}

func TestCreateFails(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		get  func(*corev1.Pod)
		want string
	}{
		"stopped":  {func(pod *corev1.Pod) { pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Evicted" }, "Evicted"},
		"replaced": {func(pod *corev1.Pod) { pod.UID = "other" }, "deleted"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := cluster(t, test.get)
			_, err := r.CreateSandbox(t.Context(), testSpec())
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("error = %v, want it to mention %q", err, test.want)
			}
		})
	}
}

func TestCreateTimeoutTellsWhy(t *testing.T) {
	t.Parallel()
	r, client := cluster(t, func(pod *corev1.Pod) {
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name:  "install-agent",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
		}}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*pollInterval)
	defer cancel()
	_, err := r.CreateSandbox(ctx, testSpec())
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "ImagePullBackOff") {
		t.Errorf("error = %v", err)
	}
	// Whoever called must be able to find and delete what is left.
	refs, err := r.ListSandboxes(t.Context())
	must(t, err)
	if len(refs) != 1 {
		t.Fatalf("%d sandboxes, want 1", len(refs))
	}
	must(t, r.DeleteSandbox(t.Context(), refs[0]))
	if pods, err := client.CoreV1().Pods("sandboxes").List(t.Context(), metav1.ListOptions{}); err != nil || len(pods.Items) != 0 {
		t.Errorf("pods = %v, %v, want none", pods, err)
	}
}

func TestDeleteRequiresTheUID(t *testing.T) {
	t.Parallel()
	pods := schema.GroupResource{Resource: "pods"}
	for name, test := range map[string]struct {
		answer error
		fails  bool
	}{
		"deleted":      {nil, false},
		"gone":         {apierrors.NewNotFound(pods, "x"), false},
		"another uid":  {apierrors.NewConflict(pods, "x", errors.New("uid")), false},
		"out of order": {apierrors.NewInternalError(errors.New("etcd")), true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, client := cluster(t, nil)
			client.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				conditions := action.(clienttesting.DeleteActionImpl).DeleteOptions.Preconditions
				if conditions == nil || conditions.UID == nil || *conditions.UID != "uid-7" {
					t.Errorf("preconditions = %+v, want the UID", conditions)
				}
				return true, nil, test.answer
			})
			if err := r.DeleteSandbox(t.Context(), &hakoniwa.SandboxRef{Name: "x", UID: "uid-7"}); (err != nil) != test.fails {
				t.Errorf("error = %v", err)
			}
		})
	}
}

func TestList(t *testing.T) {
	t.Parallel()
	r, client := cluster(t, nil)
	add := func(name string, change func(*corev1.Pod)) {
		pod := testConfig().withDefaults().pod(testSpec())
		pod.Name = name
		change(pod)
		_, err := client.CoreV1().Pods("sandboxes").Create(t.Context(), pod, metav1.CreateOptions{})
		must(t, err)
	}
	add("running", func(pod *corev1.Pod) { pod.Status.Phase = corev1.PodRunning })
	add("failed", func(pod *corev1.Pod) { pod.Status.Phase = corev1.PodFailed })
	add("terminating", func(pod *corev1.Pod) { pod.DeletionTimestamp = new(metav1.Now()) })
	add("foreign", func(pod *corev1.Pod) { pod.Labels = nil })
	add("other-instance", func(pod *corev1.Pod) { pod.Labels[LabelInstance] = "other" })
	add("no-instance", func(pod *corev1.Pod) { delete(pod.Labels, LabelInstance) })
	add("damaged", func(pod *corev1.Pod) { pod.Annotations = nil })
	refs, err := r.ListSandboxes(t.Context())
	must(t, err)
	got := map[string]bool{}
	for _, ref := range refs {
		got[ref.Name] = ref.Stopped
	}
	if len(got) != 3 || got["running"] || !got["failed"] || !got["terminating"] {
		t.Errorf("stopped by name = %v", got)
	}
}

func TestAgentClient(t *testing.T) {
	t.Parallel()
	r, _ := cluster(t, nil)
	_, url, err := r.AgentClient(&hakoniwa.SandboxRef{Address: "fd00::1"})
	must(t, err)
	if url != "http://[fd00::1]:7071" {
		t.Errorf("url = %s", url)
	}
	if _, _, err := r.AgentClient(&hakoniwa.SandboxRef{}); err == nil {
		t.Error("a pod without an address has a client")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestInstanceIsRequired(t *testing.T) {
	t.Parallel()
	for _, instance := range []string{"", "not valid", "a,b=c"} {
		config := testConfig()
		config.InstanceID = instance
		if _, err := New(fake.NewClientset(), config); err == nil {
			t.Errorf("accepted instance %q", instance)
		}
	}
}
