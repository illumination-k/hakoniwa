package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/illumination-k/hakoniwa/archive"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

// excludeSet is the name under which manifests record archive.SecretsPatterns.
const excludeSet = "secrets"

// prepare archives what changed in the quiescent workspace.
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
	layer, err := archive.CreateLayer(ctx, a.config.WorkspaceDir, a.config.ArchiveDir, a.snapshotOf(req.HeadOpID), archive.Options{
		MaxBytes: req.MaxBytes,
		MaxFiles: req.MaxFiles,
		Patterns: archive.SecretsPatterns(),
	})
	if err != nil {
		return nil, archiveError(err)
	}
	if layer.File == nil {
		return &agentapi.PrepareResponse{Unchanged: true}, nil
	}
	if layer.File.Empty && req.HeadOpID == "" {
		removeFile(layer.File.Path)
		return &agentapi.PrepareResponse{Unchanged: true}, nil
	}
	chunks, err := split(layer.File, a.config.ChunkBytes)
	if err != nil {
		removeFile(layer.File.Path)
		return nil, err
	}
	a.prepared = snapshot{req.OpID, layer.Index}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.staged = &stagedLayer{opID: req.OpID, path: layer.File.Path, response: &agentapi.PrepareResponse{
		Keep:   layer.Keep,
		Chunks: chunks,
		Content: agentapi.ArchiveContent{
			Roots:           []string{archive.Root},
			FileCount:       layer.File.FileCount,
			ExcludesApplied: []string{excludeSet},
		},
	}}
	return a.staged.response, nil
}

// snapshotOf returns the index of the head, or nil if it is not known. What the
// coordinator considers the head tells whether the last prepared checkpoint was
// committed, even if the coordinator restarted since.
func (a *Agent) snapshotOf(headOpID string) *archive.Index {
	if a.prepared.opID == headOpID {
		a.saved = a.prepared
	}
	a.prepared = snapshot{}
	if a.saved.opID != headOpID {
		a.saved = snapshot{}
	}
	return a.saved.index
}

// beginPrepare returns the response if the operation is already prepared.
func (a *Agent) beginPrepare(opID string) (*agentapi.PrepareResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.staged != nil && a.staged.opID == opID {
		return a.staged.response, nil
	}
	if err := a.begin(checkpointOperation(opID)); err != nil {
		return nil, err
	}
	a.preparing = true
	return nil, nil
}

// split describes the chunks of an archive, all of the given size but the last.
func split(archived *archive.File, size int64) ([]agentapi.Chunk, error) {
	file, err := os.Open(archived.Path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	var chunks []agentapi.Chunk
	for left := archived.Size; left > 0; left -= size {
		hash := sha256.New()
		n, err := io.CopyN(hash, file, min(left, size))
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, agentapi.Chunk{SHA256: hex.EncodeToString(hash.Sum(nil)), Bytes: n})
	}
	return chunks, nil
}

func checkpointOperation(opID string) string { return "checkpoint " + opID }

// commitUpload sends the staged layer to object storage. Whether that commits a
// generation is up to the coordinator.
func (a *Agent) commitUpload(ctx context.Context, opID string, req agentapi.UploadRequest) error {
	staged, err := a.beginUpload(opID)
	if err != nil {
		return err
	}
	defer a.end()
	chunks := staged.response.Chunks
	if len(req.Chunks) != len(chunks) {
		return badRequest(fmt.Sprintf("there are %d chunks, not %d", len(chunks), len(req.Chunks)))
	}
	file, err := os.Open(staged.path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	// What an earlier request stored is not sent again: the storage may refuse to
	// overwrite it.
	for i := staged.uploaded; i < len(chunks); i++ {
		part := io.NewSectionReader(file, int64(i)*a.config.ChunkBytes, chunks[i].Bytes)
		if err := upload(ctx, a.storage, part, req.Chunks[i]); err != nil {
			return err
		}
		staged.uploaded++
	}
	return nil
}

// beginUpload claims the agent. Nothing else uses the staged layer until it is
// released.
func (a *Agent) beginUpload(opID string) (*stagedLayer, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.staged == nil || a.staged.opID != opID {
		return nil, &agentapi.Error{Status: http.StatusNotFound, Code: agentapi.CodeNotFound, Message: "no such prepared checkpoint"}
	}
	return a.staged, a.claim(checkpointOperation(opID))
}

// finish discards the staged layer of an operation, if there is one.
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
	// A failed download is not the fault of the archive.
	if failure, ok := errors.AsType[*agentapi.Error](err); ok {
		return failure
	}
	switch {
	case errors.Is(err, archive.ErrTooLarge), errors.Is(err, archive.ErrTooManyFiles), errors.Is(err, archive.ErrFileTooLarge):
		return tooLarge(err.Error())
	case errors.Is(err, archive.ErrInvalid):
		return corrupt(err.Error())
	default:
		return err
	}
}
