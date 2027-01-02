package agent

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"

	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// excludeSet is the name under which manifests record archive.SecretsPatterns.
const excludeSet = "secrets"

// prepare archives the quiescent workspace.
func (a *Agent) prepare(ctx context.Context, req agentapi.PrepareRequest) (*agentapi.PrepareResponse, error) {
	if !agentapi.ValidID(req.OpID) {
		return nil, badRequest("op_id is missing or malformed")
	}
	if req.MaxBytes <= 0 || req.MaxFiles <= 0 {
		return nil, badRequest("max_bytes and max_files must be positive")
	}
	if resp, err := a.beginPrepare(req.OpID); resp != nil || err != nil {
		return resp, err
	}
	defer a.end()
	if err := a.stopProcesses(ctx); err != nil {
		return nil, err
	}
	if err := a.discardStale(); err != nil {
		return nil, err
	}
	file, err := archive.Create(ctx, a.config.WorkspaceDir, a.config.ArchiveDir, archive.Options{
		MaxBytes: req.MaxBytes,
		MaxFiles: req.MaxFiles,
		Patterns: archive.SecretsPatterns(),
	})
	if err != nil {
		return nil, archiveError(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.staged = &stagedArchive{opID: req.OpID, file: file}
	return describe(file), nil
}

// beginPrepare returns the response if the operation is already prepared.
func (a *Agent) beginPrepare(opID string) (*agentapi.PrepareResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.staged != nil && a.staged.opID == opID {
		return describe(a.staged.file), nil
	}
	if err := a.begin(checkpointOperation(opID)); err != nil {
		return nil, err
	}
	a.preparing = true
	return nil, nil
}

func describe(file *archive.File) *agentapi.PrepareResponse {
	return &agentapi.PrepareResponse{
		SHA256: hex.EncodeToString(file.SHA256[:]),
		Bytes:  file.Size,
		Empty:  file.Empty,
		Content: agentapi.ArchiveContent{
			Roots:           []string{archive.Root},
			FileCount:       file.FileCount,
			ExcludesApplied: []string{excludeSet},
		},
	}
}

func checkpointOperation(opID string) string { return "checkpoint " + opID }

// commitUpload sends the staged archive to object storage. Whether that
// commits a generation is up to the coordinator.
func (a *Agent) commitUpload(ctx context.Context, opID string, req agentapi.UploadRequest) error {
	staged, err := a.beginUpload(opID)
	if err != nil || staged.uploaded {
		return err
	}
	defer a.end()
	if err := a.upload(ctx, staged.file, req); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.staged.uploaded = true
	return nil
}

// beginUpload claims the agent unless the archive is already uploaded.
func (a *Agent) beginUpload(opID string) (stagedArchive, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.staged == nil || a.staged.opID != opID {
		return stagedArchive{}, &agentapi.Error{Status: http.StatusNotFound, Code: agentapi.CodeNotFound, Message: "no such prepared checkpoint"}
	}
	if a.staged.uploaded {
		return *a.staged, nil
	}
	return *a.staged, a.claim(checkpointOperation(opID))
}

// finish discards the staged archive of an operation, if there is one.
func (a *Agent) finish(opID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current == checkpointOperation(opID) {
		return &agentapi.Error{Status: http.StatusConflict, Code: agentapi.CodeBusy, Message: a.current + " is in progress"}
	}
	if a.staged != nil && a.staged.opID == opID {
		a.dropStaged()
	}
	return nil
}

// archiveError maps errors of package archive to the protocol.
func archiveError(err error) error {
	switch {
	case errors.Is(err, archive.ErrTooLarge), errors.Is(err, archive.ErrTooManyFiles), errors.Is(err, archive.ErrFileTooLarge):
		return tooLarge(err.Error())
	case errors.Is(err, archive.ErrInvalid):
		return corrupt(err.Error())
	default:
		return err
	}
}
