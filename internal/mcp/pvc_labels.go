package mcp

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/snapp-incubator/openshift-mcp/internal/k8s"
	"github.com/snapp-incubator/openshift-mcp/internal/version"
)

const pvcCandidateLabel = "snappcloud.io/pvc-deletion-candidate"

type informedTeam struct {
	UID  types.UID `json:"uid"`
	Team string    `json:"team"`
}

type pvcLabelResult struct {
	Labeled int `json:"labeled"`
	Cleared int `json:"cleared"`
	Skipped int `json:"skipped"`
	Failed  int `json:"failed"`
}

// NewPVCLabelHandler exposes the label tool on its own authenticated MCP endpoint.
func NewPVCLabelHandler(c *k8s.Client, token string, log *slog.Logger) http.Handler {
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "openshift-mcp-storage", Version: version.String()}, nil)
	server.AddTool(&sdkmcp.Tool{
		Name:        "sync_unused_pvc_labels",
		Description: "Mark unused PVCs whose team was notified, and clear candidate labels from PVCs back in use.",
		Annotations: &sdkmcp.ToolAnnotations{IdempotentHint: true},
		InputSchema: objSchema(map[string]any{
			"claims": map[string]any{"type": "array", "items": objSchema(map[string]any{
				"uid": str("PVC UID from the audit"), "team": str("The team that was notified"),
			}, "uid", "team")},
		}, "claims"),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		var request struct {
			Claims []informedTeam `json:"claims"`
		}
		if err := json.Unmarshal(req.Params.Arguments, &request); err != nil || request.Claims == nil {
			return errResult("expected a claims array"), nil
		}
		requested := make(map[types.UID]string, len(request.Claims))
		for _, notice := range request.Claims {
			if notice.UID == "" || notice.Team == "" {
				return errResult("each claim requires a UID and team"), nil
			}
			if team, exists := requested[notice.UID]; exists && team != notice.Team {
				return errResult("conflicting teams for claim UID"), nil
			}
			requested[notice.UID] = notice.Team
		}
		result, err := labelPVCs(ctx, c, requested, log)
		if err != nil {
			log.Warn("could not refresh unused PVC labels", "err", err)
			return errResult("could not refresh PVC inventory"), nil
		}
		data, err := json.Marshal(result)
		if err != nil {
			return nil, err
		}
		return textResult(string(data)), nil
	})

	inner := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server },
		&sdkmcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	wantAuth := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), wantAuth) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
		inner.ServeHTTP(w, r)
	})
}

func labelPVCs(ctx context.Context, c *k8s.Client, requested map[types.UID]string, log *slog.Logger) (pvcLabelResult, error) {
	claims, err := scanPVCs(ctx, c.Dynamic)
	if err != nil {
		return pvcLabelResult{}, err
	}
	result := pvcLabelResult{Skipped: len(requested)}
	var labels map[string]map[string]string
	if len(requested) > 0 && len(claims) > 0 {
		labels, err = listNamespaceLabels(ctx, c)
		if err != nil {
			return pvcLabelResult{}, err
		}
	}
	for _, pvc := range claims {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		team, notified := requested[pvc.uid]
		var value any
		switch {
		case !pvc.inUse && notified && labels[pvc.namespace][labelTeam] == team:
			result.Skipped--
			if pvc.marked {
				continue
			}
			value = "true"
		case pvc.inUse && pvc.marked:
			value = nil
		default:
			continue
		}
		if err := patchPVCLabel(ctx, c.Dynamic, pvc, value); err != nil {
			result.Failed++
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				log.Info("PVC changed before label update", "namespace", pvc.namespace, "pvc", pvc.name, "err", err)
			} else {
				log.Warn("could not update PVC candidate label", "namespace", pvc.namespace, "pvc", pvc.name, "err", err)
			}
			continue
		}
		if value == nil {
			result.Cleared++
		} else {
			result.Labeled++
		}
	}
	return result, nil
}

func patchPVCLabel(ctx context.Context, client dynamic.Interface, pvc *claim, value any) error {
	if pvc.uid == "" || pvc.resourceVersion == "" {
		return errors.New("claim has no UID or resource version")
	}
	// A merge patch preserves other labels. The version conditions the
	// update on the exact PVC seen by this scan.
	payload, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"uid": pvc.uid, "resourceVersion": pvc.resourceVersion,
			"labels": map[string]any{pvcCandidateLabel: value},
		},
	})
	if err != nil {
		return err
	}
	_, err = client.Resource(pvcResource).Namespace(pvc.namespace).Patch(ctx, pvc.name,
		types.MergePatchType, payload, metav1.PatchOptions{})
	return err
}
