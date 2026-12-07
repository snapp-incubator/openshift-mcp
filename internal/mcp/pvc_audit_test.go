package mcp

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/snapp-incubator/openshift-mcp/internal/k8s"
	"k8s.io/client-go/rest"
)

type testAPI map[string]string

func (api testAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		return nil, fmt.Errorf("unexpected Kubernetes request: %s %s", req.Method, req.URL.Path)
	}
	key := req.URL.Path
	if next := req.URL.Query().Get("continue"); next != "" {
		key += " " + next
	}
	items, found := api[key]
	if !found {
		return nil, fmt.Errorf("unexpected Kubernetes list: %s", key)
	}
	status := http.StatusOK
	body := `{"apiVersion":"v1","kind":"List","metadata":{},"items":[` + items + `]}`
	switch key {
	case "/api/v1/persistentvolumeclaims":
		body = strings.Replace(body, `"metadata":{}`, `"metadata":{"continue":"next"}`, 1)
	case "/apis/apps.openshift.io/v1/deploymentconfigs":
		status = http.StatusNotFound
		body = `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404}`
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

func TestUnusedPVCAudit(t *testing.T) {
	api := testAPI{
		"/api/v1/persistentvolumeclaims": `
			{"metadata":{"namespace":"app","name":"orphan"}},
			{"metadata":{"namespace":"app","name":"direct"}},
			{"metadata":{"namespace":"app","name":"data-db-12"}},
			{"metadata":{"namespace":"app","name":"data-running-12"}},
			{"metadata":{"namespace":"app","name":"still-mounted"}},
			{"metadata":{"namespace":"app","name":"pending-workload"}},
			{"metadata":{"namespace":"app","name":"previous-revision"}},
			{"metadata":{"namespace":"app","name":"scheduled"}},
			{"metadata":{"namespace":"app","name":"worker-cache"}},
			{"metadata":{"namespace":"app","name":"deleting","deletionTimestamp":"2026-12-07T06:00:00Z"}}`,
		"/api/v1/persistentvolumeclaims next": `
			{"metadata":{"namespace":"stage","name":"still-mounted"}},
			{"metadata":{"namespace":"payments","name":"other-team"}},
			{"metadata":{"namespace":"unowned","name":"no-team"}}`,
		"/apis/apps/v1/deployments": `
			{"metadata":{"namespace":"app","name":"paused"},"spec":{"replicas":0,"template":{"spec":{"volumes":[
				{"persistentVolumeClaim":{"claimName":"direct"}},
				{"persistentVolumeClaim":{"claimName":"still-mounted"}}
			]}}}},
			{"metadata":{"namespace":"app","name":"web","uid":"web"},"spec":{"replicas":1,"template":{"spec":{"volumes":[
				{"persistentVolumeClaim":{"claimName":"pending-workload"}}
			]}}}}`,
		"/apis/apps.openshift.io/v1/deploymentconfigs": "",
		"/apis/apps/v1/replicasets": `
			{"metadata":{"namespace":"app","name":"web-old","ownerReferences":[
				{"apiVersion":"apps/v1","kind":"Deployment","name":"web","uid":"web","controller":true}
			]},"spec":{"replicas":0,"template":{"spec":{"volumes":[
				{"persistentVolumeClaim":{"claimName":"previous-revision"}}
			]}}}}`,
		"/api/v1/replicationcontrollers": "",
		"/apis/apps/v1/statefulsets": `
			{"metadata":{"namespace":"app","name":"db"},"spec":{"replicas":0,"volumeClaimTemplates":[{"metadata":{"name":"data"}}]}},
			{"metadata":{"namespace":"app","name":"running"},"spec":{"replicas":1,"volumeClaimTemplates":[{"metadata":{"name":"data"}}]}}`,
		"/apis/apps/v1/daemonsets": "",
		"/apis/batch/v1/cronjobs": `
			{"metadata":{"namespace":"app","name":"scheduled-job"},"spec":{"jobTemplate":{"spec":{"template":{"spec":{"volumes":[
				{"persistentVolumeClaim":{"claimName":"scheduled"}}
			]}}}}}}`,
		"/apis/batch/v1/jobs": "",
		"/api/v1/pods": `
			{"metadata":{"namespace":"app","name":"worker","deletionTimestamp":"2026-12-07T06:00:00Z"},"spec":{"volumes":[
				{"persistentVolumeClaim":{"claimName":"still-mounted"}},
				{"name":"cache","ephemeral":{"volumeClaimTemplate":{}}}
			]}}`,
	}
	client, err := dynamic.NewForConfig(&rest.Config{Host: "https://cluster.example", Transport: api})
	if err != nil {
		t.Fatal(err)
	}
	namespaces := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app", Labels: map[string]string{labelTeam: "infra"}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "stage", Labels: map[string]string{labelTeam: "infra"}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "payments", Labels: map[string]string{labelTeam: "billing"}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "unowned"}},
	)
	result, err := handleUnusedPVCAudit(t.Context(), &k8s.Client{Dynamic: client, Clientset: namespaces}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, pvc := range result.(pvcAudit).Items {
		got = append(got, pvc.Team+":"+pvc.Namespace+"/"+pvc.Name+"="+strings.Join(pvc.ScaledBy, ","))
	}
	want := []string{
		"infra:app/data-db-12=StatefulSet/db", "infra:app/direct=Deployment/paused", "infra:app/orphan=",
		"billing:payments/other-team=", "infra:stage/still-mounted=", ":unowned/no-team=",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("unused PVCs = %v, want %v", got, want)
	}

	// An incomplete inventory cannot supply reliable unused PVC findings.
	delete(api, "/apis/batch/v1/jobs")
	if _, err := handleUnusedPVCAudit(t.Context(), &k8s.Client{Dynamic: client, Clientset: namespaces}, nil); err == nil {
		t.Fatal("audit succeeded with an incomplete workload inventory")
	}
}
