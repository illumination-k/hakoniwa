package agent

import (
	"context"
	"errors"
	"net/http"

	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
	"github.com/illumination-k/hakoniwa/workspace"
)

// excludeSet is the name under which manifests record archive.SecretsPatterns.
const excludeSet = "secrets"

func (a *Agent) prepare(ctx context.Context, req agentapi.PrepareRequest) (*agentapi.PrepareResponse, error) {
	if !agentapi.ValidID(req.OpID) {
		return nil, badRequest("op_id is missing or malformed")
	}
	prepared, err := a.workspace.Prepare(ctx, req.OpID, req.HeadOpID, workspace.Limits{MaxBytes: req.MaxBytes, MaxFiles: req.MaxFiles})
	if err != nil {
		return nil, protocolError(err)
	}
	if prepared.Unchanged {
		return &agentapi.PrepareResponse{Unchanged: true}, nil
	}
	chunks := make([]agentapi.Chunk, len(prepared.Chunks))
	for i, chunk := range prepared.Chunks {
		chunks[i] = agentapi.Chunk(chunk)
	}
	return &agentapi.PrepareResponse{
		Keep:   prepared.Keep,
		Chunks: chunks,
		Content: agentapi.ArchiveContent{
			Roots:           []string{archive.Root},
			FileCount:       prepared.FileCount,
			ExcludesApplied: []string{excludeSet},
		},
	}, nil
}

func (a *Agent) commitUpload(ctx context.Context, opID string, req agentapi.UploadRequest) error {
	targets := make([]workspace.Target, len(req.Chunks))
	for i, chunk := range req.Chunks {
		targets[i] = workspace.Target(chunk)
	}
	return protocolError(a.workspace.Upload(ctx, opID, targets))
}

// restore may leave the workspace incomplete. The coordinator then discards the
// sandbox.
func (a *Agent) restore(ctx context.Context, req agentapi.RestoreRequest) error {
	if !agentapi.ValidID(req.OpID) {
		return badRequest("op_id is missing or malformed")
	}
	layers := make([]workspace.Layer, len(req.Layers))
	for i, layer := range req.Layers {
		for _, chunk := range layer.Chunks {
			layers[i].Chunks = append(layers[i].Chunks, workspace.Source{URL: chunk.URL, Chunk: workspace.Chunk(chunk.Chunk)})
		}
	}
	return protocolError(a.workspace.Restore(ctx, req.OpID, layers, workspace.Limits{MaxBytes: req.MaxBytes, MaxFiles: req.MaxFiles}))
}

// protocolError maps errors of package workspace to the protocol.
func protocolError(err error) error {
	if err == nil {
		return nil
	}
	// This is what stopProcesses returns.
	if failure, ok := errors.AsType[*agentapi.Error](err); ok {
		return failure
	}
	for _, kind := range []struct {
		err    error
		status int
		code   agentapi.ErrorCode
	}{
		{workspace.ErrBusy, http.StatusConflict, agentapi.CodeBusy},
		{workspace.ErrInvalidArgument, http.StatusBadRequest, agentapi.CodeBadRequest},
		{workspace.ErrNotPrepared, http.StatusNotFound, agentapi.CodeNotFound},
		{workspace.ErrTooLarge, http.StatusRequestEntityTooLarge, agentapi.CodeTooLarge},
		{workspace.ErrCorrupt, http.StatusUnprocessableEntity, agentapi.CodeCorrupt},
		{workspace.ErrStorage, http.StatusBadGateway, agentapi.CodeStorage},
	} {
		if errors.Is(err, kind.err) {
			return &agentapi.Error{Status: kind.status, Code: kind.code, Message: err.Error()}
		}
	}
	return err
}
