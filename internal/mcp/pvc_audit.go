package mcp

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/snapp-incubator/openshift-mcp/internal/k8s"
)

type objectKey struct {
	namespace string
	name      string
}

func keyOf(obj *unstructured.Unstructured) objectKey {
	return objectKey{namespace: obj.GetNamespace(), name: obj.GetName()}
}

type claim struct {
	objectKey
	uid             types.UID
	resourceVersion string
	marked          bool
	inUse           bool
	scaledBy        []string
}

var (
	pvcResource = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	podResource = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
)

type workloadType struct {
	resource   schema.GroupVersionResource
	kind       string
	scaleField string
}

// Parent controllers are visited before their children. A retired revision
// inherits its parent's scale, since its volume may still be needed for rollback.
var workloadTypes = []workloadType{
	{schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, "Deployment", "replicas"},
	{schema.GroupVersionResource{Group: "apps.openshift.io", Version: "v1", Resource: "deploymentconfigs"}, "DeploymentConfig", "replicas"},
	{schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}, "ReplicaSet", "replicas"},
	{schema.GroupVersionResource{Version: "v1", Resource: "replicationcontrollers"}, "ReplicationController", "replicas"},
	{schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}, "StatefulSet", "replicas"},
	{schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}, "DaemonSet", ""},
	{schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}, "CronJob", ""},
	{schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}, "Job", "parallelism"},
}

type usage struct {
	workload string
	atZero   bool
}

func (c *claim) reference(ref usage) {
	if ref.atZero {
		c.scaledBy = append(c.scaledBy, ref.workload)
		return
	}
	c.inUse = true
}

type unusedClaim struct {
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	UID       types.UID `json:"uid"`
	Team      string    `json:"team,omitempty"`
	ScaledBy  []string  `json:"scaledBy,omitempty"`
}

type pvcAudit struct {
	Items []unusedClaim `json:"items"`
}

func handleUnusedPVCAudit(ctx context.Context, c *k8s.Client, _ args) (any, error) {
	claims, err := scanPVCs(ctx, c.Dynamic)
	if err != nil {
		return nil, err
	}
	unused := unusedClaims(claims)
	result := pvcAudit{Items: make([]unusedClaim, 0, len(unused))}
	if len(unused) == 0 {
		return result, nil
	}
	labels, err := listNamespaceLabels(ctx, c)
	if err != nil {
		return nil, err
	}
	for _, pvc := range unused {
		result.Items = append(result.Items, unusedClaim{
			Namespace: pvc.namespace, Name: pvc.name, UID: pvc.uid,
			Team: labels[pvc.namespace][labelTeam], ScaledBy: pvc.scaledBy,
		})
	}
	return result, nil
}

func scanPVCs(ctx context.Context, client dynamic.Interface) (map[objectKey]*claim, error) {
	claims := make(map[objectKey]*claim)
	// Group generated claim names by <template>-<statefulset>.
	templateClaims := make(map[objectKey][]*claim)
	err := listObjects(ctx, client, pvcResource, false, func(obj *unstructured.Unstructured) {
		if obj.GetDeletionTimestamp() != nil {
			return
		}
		key := keyOf(obj)
		pvc := &claim{
			objectKey: key, uid: obj.GetUID(), resourceVersion: obj.GetResourceVersion(),
			marked: obj.GetLabels()[pvcCandidateLabel] == "true",
		}
		claims[key] = pvc
		if prefix, ok := statefulClaimPrefix(key.name); ok {
			templateKey := objectKey{namespace: key.namespace, name: prefix}
			templateClaims[templateKey] = append(templateClaims[templateKey], pvc)
		}
	})
	if err != nil || len(claims) == 0 {
		return nil, err
	}

	parents := make(map[types.UID]usage)
	deploymentConfigs := make(map[objectKey]usage)
	for _, kind := range workloadTypes {
		err := listObjects(ctx, client, kind.resource, kind.kind == "DeploymentConfig", func(obj *unstructured.Unstructured) {
			ref := usage{workload: kind.kind + "/" + obj.GetName()}
			if kind.scaleField != "" {
				scale, found, _ := unstructured.NestedInt64(obj.Object, "spec", kind.scaleField)
				ref.atZero = found && scale == 0
			}
			switch kind.kind {
			case "Deployment", "DeploymentConfig":
				if uid := obj.GetUID(); uid != "" {
					parents[uid] = ref
				}
				if kind.kind == "DeploymentConfig" {
					deploymentConfigs[keyOf(obj)] = ref
				}
			case "ReplicaSet", "ReplicationController":
				if ref.atZero {
					if owner := metav1.GetControllerOfNoCopy(obj); owner != nil {
						if parent, ok := parents[owner.UID]; ok {
							ref = parent
						}
					} else if kind.kind == "ReplicationController" {
						// Older OpenShift rollout revisions can use an annotation.
						config := obj.GetAnnotations()["openshift.io/deployment-config.name"]
						if parent, ok := deploymentConfigs[objectKey{obj.GetNamespace(), config}]; ok {
							ref = parent
						}
					}
				}
			}

			podSpec := []string{"spec", "template", "spec"}
			if kind.kind == "CronJob" {
				podSpec = []string{"spec", "jobTemplate", "spec", "template", "spec"}
			}
			recordVolumes(claims, obj, ref, false, podSpec...)

			if kind.kind == "StatefulSet" {
				templates, _, _ := unstructured.NestedSlice(obj.Object, "spec", "volumeClaimTemplates")
				for _, item := range templates {
					template, _ := item.(map[string]any)
					name, _, _ := unstructured.NestedString(template, "metadata", "name")
					if name != "" {
						key := objectKey{obj.GetNamespace(), name + "-" + obj.GetName()}
						for _, pvc := range templateClaims[key] {
							pvc.reference(ref)
						}
					}
				}
			}
		})
		if err != nil {
			return nil, err
		}
	}

	// Read Pods after controllers to catch remaining Pods during a scale-down.
	err = listObjects(ctx, client, podResource, false, func(obj *unstructured.Unstructured) {
		recordVolumes(claims, obj, usage{}, true, "spec")
	})
	if err != nil {
		return nil, err
	}
	return claims, nil
}

func unusedClaims(claims map[objectKey]*claim) []claim {
	var found []claim
	for _, pvc := range claims {
		if !pvc.inUse {
			slices.Sort(pvc.scaledBy)
			pvc.scaledBy = slices.Compact(pvc.scaledBy)
			found = append(found, *pvc)
		}
	}
	slices.SortFunc(found, func(a, b claim) int {
		if diff := strings.Compare(a.namespace, b.namespace); diff != 0 {
			return diff
		}
		return strings.Compare(a.name, b.name)
	})
	return found
}

func statefulClaimPrefix(name string) (string, bool) {
	i := strings.LastIndexByte(name, '-')
	if i < 1 {
		return "", false
	}
	suffix := name[i+1:]
	ordinal, err := strconv.ParseUint(suffix, 10, 31)
	return name[:i], err == nil && strconv.FormatUint(ordinal, 10) == suffix
}

func recordVolumes(claims map[objectKey]*claim, obj *unstructured.Unstructured, ref usage, isPod bool, podSpec ...string) {
	volumes, _, _ := unstructured.NestedSlice(obj.Object, append(podSpec, "volumes")...)
	for _, item := range volumes {
		volume, _ := item.(map[string]any)
		name, _, _ := unstructured.NestedString(volume, "persistentVolumeClaim", "claimName")
		if _, ephemeral := volume["ephemeral"]; isPod && ephemeral {
			volumeName, _, _ := unstructured.NestedString(volume, "name")
			name = obj.GetName() + "-" + volumeName
		}
		if pvc := claims[objectKey{obj.GetNamespace(), name}]; pvc != nil {
			pvc.reference(ref)
		}
	}
}

func listObjects(ctx context.Context, client dynamic.Interface, resource schema.GroupVersionResource, optional bool, visit func(*unstructured.Unstructured)) error {
	return k8s.ListPages(func(opts metav1.ListOptions) (string, error) {
		page, err := client.Resource(resource).List(ctx, opts)
		if optional && opts.Continue == "" && apierrors.IsNotFound(err) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("list %s: %w", resource.GroupResource(), err)
		}
		for i := range page.Items {
			visit(&page.Items[i])
		}
		return page.GetContinue(), nil
	})
}
