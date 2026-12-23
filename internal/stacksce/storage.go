// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/stacks"
	"github.com/hashicorp/terraform/internal/stacksce/stacksce1"
)

// StateRootDir is where Stacks CE keeps one state file per deployment. The
// name echoes the terraform.tfstate.d directory used for CLI workspaces with
// the local backend.
const StateRootDir = "terraform.tfstacks.d"

// StateFilename is the name of each deployment's state file. The extension
// and encoding match the raw state artifact that HCP Terraform stores for a
// stack deployment, so the file can be uploaded there directly.
const StateFilename = "state.tfstackstate"

const stateFormatVersion = 1

// StatePath returns the path of the state file for the given deployment.
func StatePath(deployment string) string {
	return filepath.Join(StateRootDir, deployment, StateFilename)
}

// NewState returns an empty deployment state.
func NewState() *stacksce1.StackState {
	return &stacksce1.StackState{
		FormatVersion: stateFormatVersion,
		Raw:           map[string]*anypb.Any{},
		Descriptions:  map[string]*stacks.AppliedChange_ChangeDescription{},
	}
}

// LoadState reads the state for the given deployment, returning an empty
// state if the deployment has never been applied.
func LoadState(deployment string) (*stacksce1.StackState, error) {
	src, err := os.ReadFile(StatePath(deployment))
	if errors.Is(err, os.ErrNotExist) {
		return NewState(), nil
	}
	if err != nil {
		return nil, err
	}
	return DecodeState(src)
}

// DecodeState decodes a .tfstackstate file.
func DecodeState(src []byte) (*stacksce1.StackState, error) {
	state := &stacksce1.StackState{}
	if err := proto.Unmarshal(src, state); err != nil {
		return nil, fmt.Errorf("invalid stack state: %w", err)
	}
	if state.FormatVersion != stateFormatVersion {
		return nil, fmt.Errorf("unsupported stack state format version %d", state.FormatVersion)
	}
	if state.Raw == nil {
		state.Raw = map[string]*anypb.Any{}
	}
	if state.Descriptions == nil {
		state.Descriptions = map[string]*stacks.AppliedChange_ChangeDescription{}
	}
	return state, nil
}

// SaveState atomically replaces the state for the given deployment.
func SaveState(deployment string, state *stacksce1.StackState) error {
	src, err := encodeState(state)
	if err != nil {
		return err
	}
	return writeFileAtomic(StatePath(deployment), src)
}

func encodeState(state *stacksce1.StackState) ([]byte, error) {
	return proto.MarshalOptions{Deterministic: true}.Marshal(state)
}

// StateChecksum returns a checksum of the given deployment's current state
// file, or the empty string if it has no state file yet. Saved plans record
// this so that applying a stale plan can be rejected.
func StateChecksum(deployment string) (string, error) {
	src, err := os.ReadFile(StatePath(deployment))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(src)
	return hex.EncodeToString(sum[:]), nil
}

// UndeclaredDeployment is a deployment that still has resources in its
// local state but is no longer declared in the deployment configuration.
type UndeclaredDeployment struct {
	Name      string
	Resources int
}

// UndeclaredDeployments returns the deployments that have resources in their
// local state but aren't in declared, in name order.
func UndeclaredDeployments(declared func(name string) bool) ([]UndeclaredDeployment, error) {
	entries, err := os.ReadDir(StateRootDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ret []UndeclaredDeployment
	for _, entry := range entries {
		if !entry.IsDir() || declared(entry.Name()) {
			continue
		}
		state, err := LoadState(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("reading state for deployment %q: %w", entry.Name(), err)
		}
		if n := StateResourceCount(state); n > 0 {
			ret = append(ret, UndeclaredDeployment{Name: entry.Name(), Resources: n})
		}
	}
	return ret, nil
}

// LockState takes a simple lock on the given deployment's state,
// returning a function that releases it.
func LockState(deployment, operation string) (func() error, error) {
	dir := filepath.Join(StateRootDir, deployment)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, ".lock.info")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			info, _ := os.ReadFile(lockPath)
			return nil, fmt.Errorf("the state for deployment %q is locked by another operation:\n%s\nIf you're sure no other operation is running, delete %s", deployment, info, lockPath)
		}
		return nil, err
	}
	hostname, _ := os.Hostname()
	fmt.Fprintf(f, "Operation: %s\nWho:       %s (pid %d)\nCreated:   %s\n", operation, hostname, os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	f.Close()
	return func() error {
		return os.Remove(lockPath)
	}, nil
}

// ApplyChange updates a state according to the rules for interpreting the
// AppliedChange events emitted by Stacks.ApplyStackChanges.
func ApplyChange(state *stacksce1.StackState, change *stacks.AppliedChange) {
	for _, raw := range change.Raw {
		if raw.Value == nil {
			delete(state.Raw, raw.Key)
			continue
		}
		state.Raw[raw.Key] = raw.Value
	}
	for _, desc := range change.Descriptions {
		if _, deleted := desc.Description.(*stacks.AppliedChange_ChangeDescription_Deleted); deleted {
			delete(state.Descriptions, desc.Key)
			continue
		}
		state.Descriptions[desc.Key] = desc
	}
}

// SavedPlan is the content of a plan file created by "terraform plan -out"
// for a stack. It holds one raw stack plan per deployment.
//
// The file is a zip archive, like the plan files used for workspaces, but
// its contents are entirely different: each deployment's plan is stored as
// deployments/<name>.tfstackplan, which uses the same encoding as the raw
// plan artifact HCP Terraform stores for a deployment step.
type SavedPlan struct {
	Manifest SavedPlanManifest
	Plans    map[string]*stacksce1.StackPlan
}

// SavedPlanManifest records the metadata needed to safely apply a saved
// plan.
type SavedPlanManifest struct {
	FormatVersion int                          `json:"format_version"`
	Deployments   []SavedPlanDeploymentSummary `json:"deployments"`
}

type SavedPlanDeploymentSummary struct {
	Name string `json:"name"`

	// PriorStateChecksum is the result of StateChecksum for the deployment
	// at plan time.
	PriorStateChecksum string `json:"prior_state_checksum"`
}

const savedPlanManifestName = "stacks-ce-manifest.json"

// IsSavedStackPlan returns true if the given file is a stack plan created
// by WriteSavedPlan.
func IsSavedStackPlan(filename string) bool {
	r, err := zip.OpenReader(filename)
	if err != nil {
		return false
	}
	defer r.Close()
	for _, f := range r.File {
		if f.Name == savedPlanManifestName {
			return true
		}
	}
	return false
}

// WriteSavedPlan writes a saved plan file.
func WriteSavedPlan(filename string, plan *SavedPlan) error {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)

	manifest, err := json.MarshalIndent(plan.Manifest, "", "  ")
	if err != nil {
		return err
	}
	mf, err := w.Create(savedPlanManifestName)
	if err != nil {
		return err
	}
	if _, err := mf.Write(manifest); err != nil {
		return err
	}

	for _, d := range plan.Manifest.Deployments {
		src, err := proto.MarshalOptions{Deterministic: true}.Marshal(plan.Plans[d.Name])
		if err != nil {
			return err
		}
		f, err := w.Create(fmt.Sprintf("deployments/%s.tfstackplan", d.Name))
		if err != nil {
			return err
		}
		if _, err := f.Write(src); err != nil {
			return err
		}
	}
	if err := w.Close(); err != nil {
		return err
	}
	return writeFileAtomic(filename, buf.Bytes())
}

// ReadSavedPlan reads a saved plan file.
func ReadSavedPlan(filename string) (*SavedPlan, error) {
	r, err := zip.OpenReader(filename)
	if err != nil {
		return nil, err
	}
	defer r.Close()

	ret := &SavedPlan{Plans: make(map[string]*stacksce1.StackPlan)}
	for _, f := range r.File {
		src, err := readZipFile(f)
		if err != nil {
			return nil, err
		}
		switch {
		case f.Name == savedPlanManifestName:
			if err := json.Unmarshal(src, &ret.Manifest); err != nil {
				return nil, fmt.Errorf("invalid plan manifest: %w", err)
			}
		case strings.HasPrefix(f.Name, "deployments/") && strings.HasSuffix(f.Name, ".tfstackplan"):
			name := strings.TrimSuffix(strings.TrimPrefix(f.Name, "deployments/"), ".tfstackplan")
			plan := &stacksce1.StackPlan{}
			if err := proto.Unmarshal(src, plan); err != nil {
				return nil, fmt.Errorf("invalid plan for deployment %q: %w", name, err)
			}
			ret.Plans[name] = plan
		}
	}
	if ret.Manifest.FormatVersion != 1 {
		return nil, fmt.Errorf("unsupported stack plan format version %d", ret.Manifest.FormatVersion)
	}
	return ret, nil
}

func readZipFile(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func writeFileAtomic(filename string, src []byte) error {
	dir := filepath.Dir(filename)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(filename))
	if err != nil {
		return err
	}
	if _, err := tmp.Write(src); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), filename)
}
