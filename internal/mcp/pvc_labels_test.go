package mcp

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/snapp-incubator/openshift-mcp/internal/k8s"
)

func TestPVCLabelEndpointRechecksClaims(t *testing.T) {
	newPVC := func(name string, marked bool) *corev1.PersistentVolumeClaim {
		labels := map[string]string{"owner": "app"}
		if marked {
			labels[pvcCandidateLabel] = "true"
		}
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Namespace: "app", Name: name, UID: types.UID(name), ResourceVersion: "7", Labels: labels,
		}}
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	listKinds := map[schema.GroupVersionResource]string{
		pvcResource: "PersistentVolumeClaimList", podResource: "PodList",
	}
	for _, kind := range workloadTypes {
		listKinds[kind.resource] = kind.kind + "List"
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds,
		newPVC("unused", false), newPVC("active", true), newPVC("unnotified", false), newPVC("new-uid", false),
		newPVC("ownership-changed", false),
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "app-pod"}, Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{{Name: "volume", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "active"},
			}}},
		}},
	)
	namespaces := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "app", Labels: map[string]string{labelTeam: "team"},
	}})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	token := strings.Repeat("x", 32)
	handler := NewPVCLabelHandler(&k8s.Client{Dynamic: dyn, Clientset: namespaces}, token, logger)
	request := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sync_unused_pvc_labels","arguments":{"claims":[{"uid":"unused","team":"team"},{"uid":"active","team":"team"},` +
		`{"uid":"old-uid","team":"team"},{"uid":"ownership-changed","team":"other-team"}]}}}`
	call := func(auth, payload string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/storage/mcp", strings.NewReader(payload))
		r.Header.Set("Authorization", auth)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		return response
	}
	if response := call("Bearer invalid", request); response.Code != http.StatusUnauthorized || len(dyn.Actions()) != 0 {
		t.Fatalf("unauthenticated request reached Kubernetes: status=%d actions=%v", response.Code, dyn.Actions())
	}
	listing := call("Bearer "+token, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	if listing.Code != http.StatusOK || !strings.Contains(listing.Body.String(), `"name":"sync_unused_pvc_labels"`) || len(dyn.Actions()) != 0 {
		t.Fatalf("unexpected tool listing: %s", listing.Body.String())
	}
	decode := func(response *httptest.ResponseRecorder) (string, bool) {
		t.Helper()
		var rpc struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &rpc) != nil || len(rpc.Result.Content) != 1 {
			t.Fatalf("unexpected MCP result (%d): %s", response.Code, response.Body.String())
		}
		return rpc.Result.Content[0].Text, rpc.Result.IsError
	}
	body, isError := decode(call("Bearer "+token, request))
	var result pvcLabelResult
	if isError || json.Unmarshal([]byte(body), &result) != nil {
		t.Fatalf("unexpected tool result: %s", body)
	}
	if want := (pvcLabelResult{Labeled: 1, Cleared: 1, Skipped: 3}); result != want {
		t.Fatalf("label result = %+v, want %+v", result, want)
	}
	patches := 0
	for _, action := range dyn.Actions() {
		if patch, ok := action.(clienttesting.PatchAction); ok {
			patches++
			if patch.GetPatchType() != types.MergePatchType || !strings.Contains(string(patch.GetPatch()), `"resourceVersion":"7"`) {
				t.Fatalf("unexpected patch: %s", patch.GetPatch())
			}
		}
	}
	if patches != 2 {
		t.Fatalf("patches = %d, want 2", patches)
	}
	for name, want := range map[string]string{"unused": "true", "active": "", "unnotified": "", "new-uid": "", "ownership-changed": ""} {
		pvc, err := dyn.Resource(pvcResource).Namespace("app").Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		labels := pvc.GetLabels()
		if labels[pvcCandidateLabel] != want || labels["owner"] != "app" {
			t.Errorf("%s labels = %v, candidate label want %q", name, labels, want)
		}
	}

	dyn.ClearActions()
	dyn.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("pods not available")
	})
	if body, isError := decode(call("Bearer "+token, request)); !isError || !strings.Contains(body, "could not refresh PVC inventory") {
		t.Fatalf("incomplete scan returned %s", body)
	}
	for _, action := range dyn.Actions() {
		if action.GetVerb() == "patch" {
			t.Fatalf("incomplete scan wrote a label: %v", action)
		}
	}
}
