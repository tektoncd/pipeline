/*
Copyright 2019 The Tekton Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package entrypoint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"cel.dev/cel-go/cel"
	"github.com/tektoncd/pipeline/internal/artifactref"
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1/types"
	"github.com/tektoncd/pipeline/pkg/artifactstorage"
	"github.com/tektoncd/pipeline/pkg/entrypoint/pipeline"
	"github.com/tektoncd/pipeline/pkg/internal/resultref"
	"github.com/tektoncd/pipeline/pkg/result"
	"github.com/tektoncd/pipeline/pkg/termination"
)

// RFC3339 with millisecond
const (
	timeFormat             = "2006-01-02T15:04:05.000Z07:00"
	ContinueOnError        = "continue"
	FailOnError            = "stopAndFail"
	ContinueAndFailOnError = "continueAndFail"
)

const (
	breakpointExitSuffix                     = ".breakpointexit"
	breakpointBeforeStepSuffix               = ".beforestepexit"
	ResultExtractionMethodTerminationMessage = "termination-message"
	TerminationReasonSkipped                 = "Skipped"
	TerminationReasonCancelled               = "Cancelled"
	TerminationReasonTimeoutExceeded         = "TimeoutExceeded"
	// DownwardMountCancelFile is cancellation file mount to step, entrypoint will check this file to cancel the step.
	downwardMountPoint      = "/tekton/downward"
	downwardMountCancelFile = "cancel"
	stepPrefix              = "step-"
)
const (
	// CredsDir is the directory where credentials are placed to meet the legacy credentials
	// helpers image (aka "creds-init") contract
	CredsDir = "/tekton/creds" // #nosec
)

var DownwardMountCancelFile string

func init() {
	DownwardMountCancelFile = filepath.Join(downwardMountPoint, downwardMountCancelFile)
}

// DebugBeforeStepError is an error means mark before step breakpoint failure
type DebugBeforeStepError string

func (e DebugBeforeStepError) Error() string {
	return string(e)
}

var (
	errDebugBeforeStep = DebugBeforeStepError("before step breakpoint error file, user decided to skip the current step execution")
)

// ScriptDir for testing
var ScriptDir = pipeline.ScriptDir

// ContextError context error type
type ContextError string

// Error implements error interface
func (e ContextError) Error() string {
	return string(e)
}

type SkipError string

func (e SkipError) Error() string {
	return string(e)
}

var (
	// ErrContextDeadlineExceeded is the error returned when the context deadline is exceeded
	ErrContextDeadlineExceeded = ContextError(context.DeadlineExceeded.Error())
	// ErrContextCanceled is the error returned when the context is canceled
	ErrContextCanceled = ContextError(context.Canceled.Error())
	// ErrSkipPreviousStepFailed is the error returned when the step is skipped due to previous step error
	ErrSkipPreviousStepFailed = SkipError("error file present, bail and skip the step")
)

// IsContextDeadlineError determine whether the error is context deadline
func IsContextDeadlineError(err error) bool {
	return errors.Is(err, ErrContextDeadlineExceeded)
}

// IsContextCanceledError determine whether the error is context canceled
func IsContextCanceledError(err error) bool {
	return errors.Is(err, ErrContextCanceled)
}

// Entrypointer holds fields for running commands with redirected
// entrypoints.
type Entrypointer struct {
	// Command is the original specified command and args.
	Command []string

	// WaitFiles is the set of files to wait for. If empty, execution
	// begins immediately.
	WaitFiles []string
	// WaitFileContent indicates the WaitFile should have non-zero size
	// before continuing with execution.
	WaitFileContent bool
	// PostFile is the file to write when complete. If not specified, no
	// file is written.
	PostFile string

	// Termination path is the path of a file to write the starting time of this endpopint
	TerminationPath string

	// Waiter encapsulates waiting for files to exist.
	Waiter Waiter
	// Runner encapsulates running commands.
	Runner Runner
	// PostWriter encapsulates writing files when complete.
	PostWriter PostWriter

	// StepResults is the set of files that might contain step results
	StepResults []string
	// Results is the set of files that might contain task results
	Results []string
	// Timeout is an optional user-specified duration within which the Step must complete
	Timeout *time.Duration
	// BreakpointOnFailure helps determine if entrypoint execution needs to adapt debugging requirements
	BreakpointOnFailure bool
	// DebugBeforeStep help user attach container before execution
	DebugBeforeStep bool
	// OnError defines exiting behavior of the entrypoint
	// set it to "stopAndFail" to indicate the entrypoint to exit the taskRun if the container exits with non zero exit code
	// set it to "continue" to indicate the entrypoint to continue executing the rest of the steps irrespective of the container exit code
	// set it to "continueAndFail" to continue executing the rest of the steps and fail the taskRun after all steps have completed
	OnError string
	// StepMetadataDir is the directory for a step where the step related metadata can be stored
	StepMetadataDir string
	// SpireWorkloadAPI connects to spire and does obtains SVID based on taskrun
	SpireWorkloadAPI EntrypointerAPIClient
	// ResultsDirectory is the directory to find results, defaults to pipeline.DefaultResultPath
	ResultsDirectory string
	// ResultExtractionMethod is the method using which the controller extracts the results from the task pod.
	ResultExtractionMethod string

	// StepWhenExpressions     a list of when expression to decide if the step should be skipped
	StepWhenExpressions v1.StepWhenExpressions

	// ArtifactsDirectory holds artifact metadata and the shared inline budget; defaults to pipeline.ArtifactsDir.
	ArtifactsDirectory string
	// CompressTerminationMessage enables flate compression of termination messages
	// to fit more results in the 4KB Kubernetes limit.
	CompressTerminationMessage bool

	// ArtifactInputs are artifacts to download before step execution.
	ArtifactInputs []ArtifactInput
	// ArtifactOutputs are artifacts to upload after step execution.
	ArtifactOutputs []ArtifactOutput
	// ArtifactInlineThreshold is the size in bytes below which content artifacts
	// are base64-inlined in the termination message instead of uploaded.
	ArtifactInlineThreshold int
	// ArtifactProvider is the storage backend for uploading/downloading content
	// artifacts. May be nil when artifact storage is disabled.
	ArtifactProvider artifactstorage.Provider
	// ArtifactTaskRun is the TaskRun name.
	ArtifactTaskRun string
	// ArtifactPipelineRun is the PipelineRun name (empty for standalone TaskRuns).
	ArtifactPipelineRun string
	// ArtifactNamespace is the namespace where the workload runs.
	ArtifactNamespace string
}

// Waiter encapsulates waiting for files to exist.
type Waiter interface {
	// Wait blocks until the specified file exists or the context is done.
	Wait(ctx context.Context, file string, expectContent bool, breakpointOnFailure bool) error
}

// Runner encapsulates running commands.
type Runner interface {
	Run(ctx context.Context, args ...string) error
}

// PostWriter encapsulates writing a file when complete.
type PostWriter interface {
	// Write writes to the path when complete.
	Write(file, content string)
}

// Go optionally waits for a file, runs the command, and writes a
// post file.
func (e Entrypointer) Go() error {
	output := []result.RunResult{}
	defer func() {
		if wErr := e.writeTerminationMessage(e.TerminationPath, output); wErr != nil {
			log.Fatalf("Error while writing message: %s", wErr)
		}
	}()

	if err := os.MkdirAll(filepath.Join(e.StepMetadataDir, "results"), os.ModePerm); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(e.StepMetadataDir, "artifacts"), os.ModePerm); err != nil {
		return err
	}
	for _, f := range e.WaitFiles {
		if err := e.Waiter.Wait(context.Background(), f, e.WaitFileContent, e.BreakpointOnFailure); err != nil {
			// An error happened while waiting, so we bail
			// *but* we write postfile to make next steps bail too.
			// In case of breakpoint on failure do not write post file.
			if !e.BreakpointOnFailure {
				e.WritePostFile(e.PostFile, err)
			}
			output = append(output, result.RunResult{
				Key:        "StartedAt",
				Value:      time.Now().Format(timeFormat),
				ResultType: result.InternalTektonResultType,
			})

			if errors.Is(err, ErrSkipPreviousStepFailed) {
				output = append(output, e.outputRunResult(TerminationReasonSkipped))
			}

			return err
		}
	}

	var err error
	if e.DebugBeforeStep {
		err = e.waitBeforeStepDebug()
	}

	output = append(output, result.RunResult{
		Key:        "StartedAt",
		Value:      time.Now().Format(timeFormat),
		ResultType: result.InternalTektonResultType,
	})

	if e.Timeout != nil && *e.Timeout < time.Duration(0) {
		err = errors.New("negative timeout specified")
	}
	ctx := context.Background()
	var cancel context.CancelFunc
	if err == nil {
		if err := e.applyStepResultSubstitutions(pipeline.StepsDir); err != nil {
			slog.Error("Error while substituting step results:", slog.Any("error", err))
		}
		if err := e.applyStepArtifactSubstitutions(pipeline.StepsDir); err != nil {
			slog.Error("Error while substituting step artifacts:", slog.Any("error", err))
		}

		// Download input artifacts before step execution, unless the
		// artifact-fetch init container already handled it (indicated
		// by the marker file).
		if !artifactsFetched() {
			for _, input := range e.ArtifactInputs {
				if input.Reference {
					continue
				}
				if dlErr := DownloadArtifact(ctx, input, e.ArtifactProvider); dlErr != nil {
					err = fmt.Errorf("downloading artifact %s: %w", input.Name, dlErr)
					break
				}
			}
		}

		// Create output artifact directories so steps can write to them.
		// For Content artifacts: Path is a directory and the step writes files into the directory.
		// For Reference artifacts: Path is a .uri file and the step writes a URI.
		for _, ao := range e.ArtifactOutputs {
			dir := ao.Path
			if ao.Type == v1.ArtifactTypeReference {
				dir = filepath.Dir(ao.Path)
			}
			if mkErr := os.MkdirAll(dir, os.ModePerm); mkErr != nil {
				slog.Error("Error creating artifact output directory", slog.String("name", ao.Name), slog.Any("error", mkErr))
				continue
			}
			// MkdirAll's mode is subject to the process umask (typically
			// 022), which would silently narrow world-writability — but the
			// task's steps may run as different UIDs and each step's
			// entrypoint must be able to write its artifacts into dirs
			// created by an earlier step's UID. Chmod is not umask-masked;
			// it fails with EPERM on an earlier step's dir, which that step
			// already widened — not an error.
			if chErr := os.Chmod(dir, os.ModePerm); chErr != nil && !os.IsPermission(chErr) {
				slog.Error("Error widening artifact output directory", slog.String("name", ao.Name), slog.Any("error", chErr))
			}
		}

		// Snapshot directory fingerprints so we only upload artifacts this step
		// changed. A fingerprint covers file paths, sizes, and modification
		// times — catching both new files and in-place overwrites that a simple
		// file count would miss.
		preStepFingerprints := make(map[string]string)
		for _, ao := range e.ArtifactOutputs {
			if ao.Type == v1.ArtifactTypeReference {
				continue
			}
			if _, statErr := os.Stat(ao.Path); os.IsNotExist(statErr) {
				preStepFingerprints[ao.Name] = ""
				continue
			}
			fp, fpErr := dirFingerprint(ao.Path)
			if fpErr != nil {
				err = fmt.Errorf("artifact %s: output directory contains unreadable files before step execution: %w", ao.Name, fpErr)
				slog.Error("Cannot fingerprint artifact output dir before step", slog.String("name", ao.Name), slog.Any("error", fpErr))
				break
			}
			preStepFingerprints[ao.Name] = fp
		}

		ctx, cancel = context.WithCancel(ctx)
		if e.Timeout != nil && *e.Timeout > time.Duration(0) {
			ctx, cancel = context.WithTimeout(ctx, *e.Timeout)
		}
		defer cancel()
		// start a goroutine to listen for cancellation file
		go func() {
			if err := e.waitingCancellation(ctx, cancel); err != nil && (!IsContextCanceledError(err) && !IsContextDeadlineError(err)) {
				slog.Error("Error while waiting for cancellation", slog.Any("error", err))
			}
		}()
		allowExec, err1 := e.allowExec()

		switch {
		case err != nil:
			// Artifact download failed (e.g. digest mismatch) — do not run the step.
		case err1 != nil:
			err = err1
		case allowExec:
			err = e.Runner.Run(ctx, e.Command...)
			// Upload output artifacts after successful step execution
			var budget *InlineBudgetTracker
			if err == nil && e.ArtifactInlineThreshold > 0 {
				var budgetErr error
				budgetFile := pipeline.InlineBudgetFile
				if e.ArtifactsDirectory != "" {
					budgetFile = filepath.Join(e.ArtifactsDirectory, filepath.Base(pipeline.InlineBudgetFile))
				}
				budget, budgetErr = NewInlineBudgetTracker(budgetFile, pipeline.PodInlineBudget)
				if budgetErr != nil {
					err = fmt.Errorf("loading inline budget: %w", budgetErr)
					slog.Error("Failed to load inline budget tracker", slog.Any("error", budgetErr))
					output = append(output, e.outputRunResult(budgetErr.Error()))
				}
			}
			var pendingResultsSize int
			if err == nil && len(e.ArtifactOutputs) > 0 {
				pendingResultsSize, err = e.estimatePendingResultsBytes()
				if err != nil {
					slog.Error("Failed to estimate pending termination message size", slog.Any("error", err))
					output = append(output, e.outputRunResult(err.Error()))
				}
			}
			if err == nil {
				uploadCtx := ctx
				meta := ArtifactMetadata{
					TaskRun:     e.ArtifactTaskRun,
					PipelineRun: e.ArtifactPipelineRun,
					Namespace:   e.ArtifactNamespace,
				}
				artifactStart := len(output)
				var inlineOutputs []inlineArtifactOutput
				for _, ao := range e.ArtifactOutputs {
					if ao.Type == v1.ArtifactTypeReference {
						if _, statErr := os.Stat(ao.Path); os.IsNotExist(statErr) {
							continue
						}
					} else {
						afterFP, fpErr := dirFingerprint(ao.Path)
						if fpErr != nil {
							err = fmt.Errorf("artifact %s: output directory contains unreadable files: %w", ao.Name, fpErr)
							slog.Error("Cannot fingerprint artifact output dir after step", slog.String("name", ao.Name), slog.Any("error", fpErr))
							output = append(output, e.outputRunResult(fpErr.Error()))
							break
						}
						if afterFP == preStepFingerprints[ao.Name] {
							continue
						}
					}
					av, uploadErr := UploadArtifact(uploadCtx, ao, e.ArtifactProvider, e.ArtifactInlineThreshold, budget, meta)
					if uploadErr != nil {
						err = mapUploadContextError(ctx, uploadErr, ao.Name)
						slog.Error("Error uploading artifact", slog.String("name", ao.Name), slog.Any("error", uploadErr))
						if !IsContextDeadlineError(err) && !IsContextCanceledError(err) {
							output = append(output, e.outputRunResult(uploadErr.Error()))
						}
						break
					}
					avJSON, jsonErr := json.Marshal(av)
					if jsonErr != nil {
						err = fmt.Errorf("marshalling artifact value %s: %w", ao.Name, jsonErr)
						break
					}
					newEntry := result.RunResult{
						Key:        "artifact-" + ao.Name,
						Value:      string(avJSON),
						ResultType: result.StepArtifactsResultType,
					}
					if av.Inline != "" && e.ArtifactProvider != nil && ao.Repository != "" {
						inlineOutputs = append(inlineOutputs, inlineArtifactOutput{
							output: ao, index: len(output), size: len(av.Inline),
						})
					}
					output = append(output, newEntry)
				}
				if err == nil && len(output) > artifactStart {
					err = e.fitArtifactOutputs(uploadCtx, output, inlineOutputs, pendingResultsSize, budget, meta)
					if err != nil {
						slog.Error("Failed to fit artifact outputs in termination message", slog.Any("error", err))
						// Do not send an oversized partial artifact message on failure.
						output = output[:artifactStart]
						if !IsContextDeadlineError(err) && !IsContextCanceledError(err) {
							output = append(output, e.outputRunResult(err.Error()))
						}
					}
				}
			}
		default:
			slog.Info("Step was skipped due to when expressions were evaluated to false.")
			output = append(output, e.outputRunResult(TerminationReasonSkipped))
			e.WritePostFile(e.PostFile, nil)
			e.WriteExitCodeFile(e.StepMetadataDir, "0")
			return nil
		}
	}

	var ee *exec.ExitError
	switch {
	case err != nil && errors.Is(err, errDebugBeforeStep):
		e.WritePostFile(e.PostFile, err)
	case err != nil && errors.Is(err, ErrContextCanceled):
		slog.Info("Step was canceling")
		output = append(output, e.outputRunResult(TerminationReasonCancelled))
		e.WritePostFile(e.PostFile, ErrContextCanceled)
		e.WriteExitCodeFile(e.StepMetadataDir, syscall.SIGKILL.String())
	case errors.Is(err, ErrContextDeadlineExceeded):
		e.WritePostFile(e.PostFile, err)
		output = append(output, e.outputRunResult(TerminationReasonTimeoutExceeded))
	case err != nil && e.BreakpointOnFailure:
		slog.Info("Skipping writing to PostFile")
	case e.OnError == ContinueOnError && errors.As(err, &ee):
		// with continue on error and an ExitError, write non-zero exit code and a post file
		exitCode := strconv.Itoa(ee.ExitCode())
		output = append(output, result.RunResult{
			Key:        "ExitCode",
			Value:      exitCode,
			ResultType: result.InternalTektonResultType,
		})
		e.WritePostFile(e.PostFile, nil)
		e.WriteExitCodeFile(e.StepMetadataDir, exitCode)
	case e.OnError == ContinueAndFailOnError && errors.As(err, &ee):
		// with continueAndFail on error and an ExitError, preserve the non-zero exit code and allow following steps to run
		exitCode := strconv.Itoa(ee.ExitCode())
		output = append(output, result.RunResult{
			Key:        "ExitCode",
			Value:      exitCode,
			ResultType: result.InternalTektonResultType,
		})
		e.WritePostFile(e.PostFile, nil)
		e.WriteExitCodeFile(e.StepMetadataDir, exitCode)
	case err == nil:
		// if err is nil, write zero exit code and a post file
		e.WritePostFile(e.PostFile, nil)
		e.WriteExitCodeFile(e.StepMetadataDir, "0")
	default:
		// for a step without continue on error and any error, write a post file with .err
		e.WritePostFile(e.PostFile, err)
	}

	// strings.Split(..) with an empty string returns an array that contains one element, an empty string.
	// This creates an error when trying to open the result folder as a file.
	if len(e.Results) >= 1 && e.Results[0] != "" {
		resultPath := pipeline.DefaultResultPath
		if e.ResultsDirectory != "" {
			resultPath = e.ResultsDirectory
		}
		if err := e.readResultsFromDisk(ctx, resultPath, result.TaskRunResultType); err != nil {
			slog.Error("Error while substituting step artifacts:", slog.Any("error", err))
			return err
		}
	}
	if len(e.StepResults) >= 1 && e.StepResults[0] != "" {
		stepResultPath := filepath.Join(e.StepMetadataDir, "results")
		if e.ResultsDirectory != "" {
			stepResultPath = e.ResultsDirectory
		}
		if err := e.readResultsFromDisk(ctx, stepResultPath, result.StepResultType); err != nil {
			slog.Error("Error while substituting step artifacts:", slog.Any("error", err))
			return err
		}
	}

	if e.ResultExtractionMethod == ResultExtractionMethodTerminationMessage {
		artifacts, artifactErr := e.readArtifactOutputs()
		if artifactErr != nil {
			return artifactErr
		}
		output = append(output, artifacts...)
	}

	return err
}

func readArtifacts(fp string, resultType result.ResultType) ([]result.RunResult, error) {
	file, err := os.ReadFile(fp)
	if os.IsNotExist(err) {
		return []result.RunResult{}, nil
	}
	if err != nil {
		return nil, err
	}
	return []result.RunResult{{Key: fp, Value: string(file), ResultType: resultType}}, nil
}

func (e Entrypointer) readArtifactOutputs() ([]result.RunResult, error) {
	// step artifacts
	fp := filepath.Join(e.StepMetadataDir, "artifacts", "provenance.json")
	artifacts, err := readArtifacts(fp, result.StepArtifactsResultType)
	if err != nil {
		return nil, fmt.Errorf("reading step artifact provenance: %w", err)
	}

	artifactsDir := pipeline.ArtifactsDir
	// task artifacts
	if e.ArtifactsDirectory != "" {
		artifactsDir = e.ArtifactsDirectory
	}
	fp = filepath.Join(artifactsDir, "provenance.json")
	taskArtifacts, err := readArtifacts(fp, result.TaskRunArtifactsResultType)
	if err != nil {
		return nil, fmt.Errorf("reading task artifact provenance: %w", err)
	}
	return append(artifacts, taskArtifacts...), nil
}

func (e Entrypointer) allowExec() (bool, error) {
	when := e.StepWhenExpressions
	m := map[string]bool{}

	for _, we := range when {
		if we.CEL == "" {
			continue
		}
		b, ok := m[we.CEL]
		if ok && !b {
			return false, nil
		}

		env, err := cel.NewEnv()
		if err != nil {
			return false, err
		}
		ast, iss := env.Compile(we.CEL)
		if iss.Err() != nil {
			return false, iss.Err()
		}
		// Generate an evaluable instance of the Ast within the environment
		prg, err := env.Program(ast)
		if err != nil {
			return false, err
		}
		// Evaluate the CEL expression
		out, _, err := prg.Eval(map[string]interface{}{})
		if err != nil {
			return false, err
		}

		b, ok = out.Value().(bool)
		if !ok {
			return false, fmt.Errorf("the CEL expression %s is not evaluated to a boolean", we.CEL)
		}
		if !b {
			return false, err
		}
		m[we.CEL] = true
	}
	return when.AllowsExecution(m), nil
}

func (e Entrypointer) waitBeforeStepDebug() error {
	log.Println(`debug before step breakpoint has taken effect, waiting for user's decision:
1) continue, use cmd: /tekton/debug/scripts/debug-beforestep-continue
2) fail-continue, use cmd: /tekton/debug/scripts/debug-beforestep-fail-continue`)
	breakpointBeforeStepPostFile := e.PostFile + breakpointBeforeStepSuffix
	if waitErr := e.Waiter.Wait(context.Background(), breakpointBeforeStepPostFile, false, false); waitErr != nil {
		log.Println("error occurred while waiting for " + breakpointBeforeStepPostFile + " : " + errDebugBeforeStep.Error())
		return errDebugBeforeStep
	}
	return nil
}

func (e Entrypointer) readResultsFromDisk(ctx context.Context, resultDir string, resultType result.ResultType) error {
	output := []result.RunResult{}
	results := e.Results
	if resultType == result.StepResultType {
		results = e.StepResults
	}
	for _, resultFile := range results {
		if resultFile == "" {
			continue
		}
		fileContents, err := os.ReadFile(filepath.Join(resultDir, resultFile))
		if os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		// if the file doesn't exist, ignore it
		output = append(output, result.RunResult{
			Key:        resultFile,
			Value:      string(fileContents),
			ResultType: resultType,
		})
	}

	signed, err := signResults(ctx, e.SpireWorkloadAPI, output)
	if err != nil {
		return err
	}
	output = append(output, signed...)

	// push output to termination path
	if e.ResultExtractionMethod == ResultExtractionMethodTerminationMessage && len(output) != 0 {
		if err := e.writeTerminationMessage(e.TerminationPath, output); err != nil {
			return err
		}
	}
	return nil
}

// writeTerminationMessage writes results to the termination message path,
// using compression if enabled.
func (e Entrypointer) writeTerminationMessage(path string, results []result.RunResult) error {
	if e.CompressTerminationMessage {
		return termination.WriteCompressedMessage(path, results)
	}
	return termination.WriteMessage(path, results)
}

// BreakpointExitCode reads the post file and returns the exit code it contains
func (e Entrypointer) BreakpointExitCode(breakpointExitPostFile string) (int, error) {
	exitCode, err := os.ReadFile(breakpointExitPostFile)
	if os.IsNotExist(err) {
		return 0, fmt.Errorf("breakpoint postfile %s not found", breakpointExitPostFile)
	}
	strExitCode := strings.TrimSuffix(string(exitCode), "\n")
	log.Println("Breakpoint exiting with exit code " + strExitCode)

	return strconv.Atoi(strExitCode)
}

// WritePostFile write the postfile
func (e Entrypointer) WritePostFile(postFile string, err error) {
	if err != nil && postFile != "" {
		postFile += ".err"
	}
	if postFile != "" {
		e.PostWriter.Write(postFile, "")
	}
}

// WriteExitCodeFile write the exitCodeFile
func (e Entrypointer) WriteExitCodeFile(stepPath, content string) {
	exitCodeFile := filepath.Join(stepPath, "exitCode")
	e.PostWriter.Write(exitCodeFile, content)
}

// waitingCancellation waiting cancellation file, if no error occurs, call cancelFunc to cancel the context
func (e Entrypointer) waitingCancellation(ctx context.Context, cancel context.CancelFunc) error {
	if err := e.Waiter.Wait(ctx, DownwardMountCancelFile, true, false); err != nil {
		return err
	}
	cancel()
	return nil
}

// CheckForBreakpointOnFailure if step up breakpoint on failure
// waiting breakpointExitPostFile to be written
func (e Entrypointer) CheckForBreakpointOnFailure() {
	if e.BreakpointOnFailure {
		log.Println(`debug onFailure breakpoint has taken effect, waiting for user's decision:
1) continue, use cmd: /tekton/debug/scripts/debug-continue
2) fail-continue, use cmd: /tekton/debug/scripts/debug-fail-continue`)
		breakpointExitPostFile := e.PostFile + breakpointExitSuffix
		if waitErr := e.Waiter.Wait(context.Background(), breakpointExitPostFile, false, false); waitErr != nil {
			log.Println("error occurred while waiting for " + breakpointExitPostFile + " : " + waitErr.Error())
		}
		// get exitcode from .breakpointexit
		exitCode, readErr := e.BreakpointExitCode(breakpointExitPostFile)
		// if readErr exists, the exitcode with default to 0 as we would like
		// to encourage to continue running the next steps in the taskRun
		if readErr != nil {
			log.Println("error occurred while reading breakpoint exit code : " + readErr.Error())
		}
		os.Exit(exitCode)
	}
}

// GetContainerName prefixes the input name with "step-"
func GetContainerName(name string) string {
	return fmt.Sprintf("%s%s", stepPrefix, name)
}

// loadStepResult reads the step result file and returns the string, array or object result value.
// expectedType is the result type the reference asks for. A reference without array indexing or an
// object key is always a string, so the file contents are used as-is instead of being unmarshalled,
// otherwise a string result holding "[]" or "{}" would be read back as an array or an object.
func loadStepResult(stepDir string, stepName string, resultName string, expectedType string) (v1.ResultValue, error) {
	v := v1.ResultValue{}
	fp := getStepResultPath(stepDir, GetContainerName(stepName), resultName)
	fileContents, err := os.ReadFile(fp)
	if err != nil {
		return v, err
	}
	if expectedType == "string" {
		v.Type = v1.ParamTypeString
		v.StringVal = string(fileContents)
		return v, nil
	}
	err = v.UnmarshalJSON(fileContents)
	if err != nil {
		return v, err
	}
	return v, nil
}

// getStepResultPath gets the path to the step result
func getStepResultPath(stepDir string, stepName string, resultName string) string {
	return filepath.Join(stepDir, stepName, "results", resultName)
}

// findReplacement looks for any usage of step results in an input string.
// If found, it loads the results from the previous steps and provides the replacement value.
func findReplacement(stepDir string, s string) (string, []string, error) {
	value := strings.TrimSuffix(strings.TrimPrefix(s, "$("), ")")
	pr, err := resultref.ParseStepExpression(value)
	if err != nil {
		return "", nil, err
	}
	result, err := loadStepResult(stepDir, pr.ResourceName, pr.ResultName, pr.ResultType)
	if err != nil {
		return "", nil, err
	}
	replaceWithArray := []string{}
	replaceWithString := ""

	switch pr.ResultType {
	case "object":
		if pr.ObjectKey != "" {
			replaceWithString = result.ObjectVal[pr.ObjectKey]
		}
	case "array":
		if pr.ArrayIdx != nil {
			replaceWithString = result.ArrayVal[*pr.ArrayIdx]
		} else {
			replaceWithArray = append(replaceWithArray, result.ArrayVal...)
		}
	// "string"
	default:
		replaceWithString = result.StringVal
	}
	return replaceWithString, replaceWithArray, nil
}

// replaceEnv performs replacements for step results in environment variables.
func replaceEnv(stepDir string) error {
	for _, e := range os.Environ() {
		pair := strings.SplitN(e, "=", 2)
		matches := resultref.StepResultRegex.FindAllStringSubmatch(pair[1], -1)
		v := pair[1]
		for _, m := range matches {
			replaceWith, _, err := findReplacement(stepDir, m[0])
			if err != nil {
				return err
			}
			v = strings.ReplaceAll(v, m[0], replaceWith)
		}
		os.Setenv(pair[0], v)
	}
	return nil
}

// replaceCommandAndArgs performs replacements for step results in e.Command
func replaceCommandAndArgs(command []string, stepDir string) ([]string, error) {
	var newCommand []string
	for _, c := range command {
		matches := resultref.StepResultRegex.FindAllStringSubmatch(c, -1)
		newC := []string{c}
		for _, m := range matches {
			replaceWithString, replaceWithArray, err := findReplacement(stepDir, m[0])
			if err != nil {
				return []string{}, fmt.Errorf("failed to find replacement for %s to replace %s", m[0], c)
			}
			// replaceWithString and replaceWithArray are mutually exclusive
			if len(replaceWithArray) > 0 {
				if c != m[0] {
					// it has to be exact in "$(steps.<step-name>.results.<result-name>[*])" format, without anything else in the original string
					return nil, errors.New("value must be in \"$(steps.<step-name>.results.<result-name>[*])\" format, when using array results")
				}
				newC = replaceWithArray
			} else {
				newC[0] = strings.ReplaceAll(newC[0], m[0], replaceWithString)
			}
		}
		newCommand = append(newCommand, newC...)
	}
	return newCommand, nil
}

// applyStepResultSubstitutions applies the runtime step result substitutions in env, args and command.
func (e *Entrypointer) applyStepResultSubstitutions(stepDir string) error {
	// env
	if err := replaceEnv(stepDir); err != nil {
		return err
	}

	// replace when
	newWhen, err := replaceWhen(stepDir, e.StepWhenExpressions)
	if err != nil {
		return err
	}
	e.StepWhenExpressions = newWhen
	// command + args
	newCommand, err := replaceCommandAndArgs(e.Command, stepDir)
	if err != nil {
		return err
	}
	e.Command = newCommand
	return nil
}

func replaceWhen(stepDir string, when v1.StepWhenExpressions) (v1.StepWhenExpressions, error) {
	for i, w := range when {
		var newValues []string
	flag:
		for _, v := range when[i].Values {
			matches := resultref.StepResultRegex.FindAllStringSubmatch(v, -1)
			newV := v
			for _, m := range matches {
				replaceWithString, replaceWithArray, err := findReplacement(stepDir, m[0])
				if err != nil {
					return v1.WhenExpressions{}, err
				}
				// replaceWithString and replaceWithArray are mutually exclusive
				if len(replaceWithArray) > 0 {
					if v != m[0] {
						// it has to be exact in "$(steps.<step-name>.results.<result-name>[*])" format, without anything else in the original string
						return nil, errors.New("value must be in \"$(steps.<step-name>.results.<result-name>[*])\" format, when using array results")
					}
					newValues = append(newValues, replaceWithArray...)
					continue flag
				}
				newV = strings.ReplaceAll(newV, m[0], replaceWithString)
			}
			newValues = append(newValues, newV)
		}
		when[i].Values = newValues

		matches := resultref.StepResultRegex.FindAllStringSubmatch(w.Input, -1)
		v := when[i].Input
		for _, m := range matches {
			replaceWith, _, err := findReplacement(stepDir, m[0])
			if err != nil {
				return v1.StepWhenExpressions{}, err
			}
			v = strings.ReplaceAll(v, m[0], replaceWith)
		}
		when[i].Input = v

		matches = resultref.StepResultRegex.FindAllStringSubmatch(w.CEL, -1)
		c := when[i].CEL
		for _, m := range matches {
			replaceWith, _, err := findReplacement(stepDir, m[0])
			if err != nil {
				return v1.StepWhenExpressions{}, err
			}
			c = strings.ReplaceAll(c, m[0], replaceWith)
		}
		when[i].CEL = c
	}
	return when, nil
}

// outputRunResult returns the run reason for a termination
func (e Entrypointer) outputRunResult(terminationReason string) result.RunResult {
	return result.RunResult{
		Key:        "Reason",
		Value:      terminationReason,
		ResultType: result.InternalTektonResultType,
	}
}

// getStepArtifactsPath gets the path to the step artifacts
func getStepArtifactsPath(stepDir string, containerName string) string {
	return filepath.Join(stepDir, containerName, "artifacts", "provenance.json")
}

// loadStepArtifacts loads and parses the artifacts file for a specified step.
func loadStepArtifacts(stepDir string, containerName string) (v1.Artifacts, error) {
	v := v1.Artifacts{}
	fp := getStepArtifactsPath(stepDir, containerName)

	fileContents, err := os.ReadFile(fp)
	if err != nil {
		return v, err
	}
	err = json.Unmarshal(fileContents, &v)
	if err != nil {
		return v, err
	}
	return v, nil
}

// getArtifactValues retrieves the values associated with a specified artifact reference.
// It parses the provided artifact template, loads the corresponding step's artifacts, and extracts the relevant values.
// If the artifact name is not specified in the template, the values of the first output are returned.
func getArtifactValues(dir string, template string) (string, error) {
	artifactTemplate, err := parseArtifactTemplate(template)

	if err != nil {
		return "", err
	}

	artifacts, err := loadStepArtifacts(dir, artifactTemplate.ContainerName)
	if err != nil {
		return "", err
	}

	// $(steps.stepName.outputs.artifactName) <- artifacts.Output[artifactName].Values
	var t []v1.Artifact
	if artifactTemplate.Type == "outputs" {
		t = artifacts.Outputs
	} else {
		t = artifacts.Inputs
	}

	for _, ar := range t {
		if ar.Name == artifactTemplate.ArtifactName {
			marshal, err := json.Marshal(ar.Values)
			if err != nil {
				return "", err
			}
			return string(marshal), err
		}
	}
	return "", fmt.Errorf("values for template %s not found", template)
}

// parseArtifactTemplate parses an artifact template string and extracts relevant information into an ArtifactTemplate struct.
// The artifact template is expected to be in the format "$(steps.<step-name>.outputs.<artifact-category-name>)".
func parseArtifactTemplate(template string) (ArtifactTemplate, error) {
	if template == "" {
		return ArtifactTemplate{}, errors.New("template is empty")
	}
	if artifactref.StepArtifactRegex.FindString(template) != template {
		return ArtifactTemplate{}, fmt.Errorf("invalid artifact template %s", template)
	}
	template = strings.TrimSuffix(strings.TrimPrefix(template, "$("), ")")
	split := strings.Split(template, ".")
	at := ArtifactTemplate{
		ContainerName: "step-" + split[1],
		Type:          split[2],
	}
	if len(split) == 4 {
		at.ArtifactName = split[3]
	}
	return at, nil
}

// ArtifactTemplate holds steps artifacts metadata parsed from step artifacts interpolation
type ArtifactTemplate struct {
	ContainerName string
	Type          string // inputs or outputs
	ArtifactName  string
}

// applyStepArtifactSubstitutions replaces artifact references within a step's command and environment variables with their corresponding values.
//
// This function is designed to handle artifact substitutions in a script file, inline command, or environment variables.
//
// Args:
//
//	stepDir: The directory of the executing step.
//
// Returns:
//
//	An error object if any issues occur during substitution.
func (e *Entrypointer) applyStepArtifactSubstitutions(stepDir string) error {
	// Script was re-written into a file, we need to read the file to and substitute the content
	// and re-write the command.
	// While param substitution cannot be used in Script from StepAction, allowing artifact substitution doesn't seem bad as
	// artifacts are unmarshalled, should be safe.
	if len(e.Command) == 1 && filepath.Dir(e.Command[0]) == filepath.Clean(ScriptDir) {
		dataBytes, err := os.ReadFile(e.Command[0])
		if err != nil {
			return err
		}
		fileContent := string(dataBytes)
		v, err := replaceValue(artifactref.StepArtifactRegex, fileContent, stepDir, getArtifactValues)
		if err != nil {
			return err
		}
		if v != fileContent {
			temp, err := writeToTempFile(v)
			if err != nil {
				return err
			}
			e.Command = []string{temp.Name()}
		}
	} else {
		command := e.Command
		var newCmd []string
		for _, c := range command {
			v, err := replaceValue(artifactref.StepArtifactRegex, c, stepDir, getArtifactValues)
			if err != nil {
				return err
			}
			newCmd = append(newCmd, v)
		}
		e.Command = newCmd
	}

	// substitute env
	for _, e := range os.Environ() {
		pair := strings.SplitN(e, "=", 2)
		v, err := replaceValue(artifactref.StepArtifactRegex, pair[1], stepDir, getArtifactValues)

		if err != nil {
			return err
		}
		os.Setenv(pair[0], v)
	}

	return nil
}

func writeToTempFile(v string) (*os.File, error) {
	tmp, err := os.CreateTemp("", "script-*")
	if err != nil {
		return nil, err
	}
	// #nosec G703 -- no path traversal with that path that comes from CreateTemp()
	err = os.Chmod(tmp.Name(), 0o755)
	if err != nil {
		return nil, err
	}
	_, err = tmp.WriteString(v)
	if err != nil {
		return nil, err
	}
	err = tmp.Close()
	if err != nil {
		return nil, err
	}
	return tmp, nil
}

// mapUploadContextError converts a standard context error from an artifact
// upload into the custom ContextError type so the status handling switch
// reports the correct termination reason. It only maps when the step context
// itself is in the matching error state; a provider-internal timeout (e.g.
// per-request HTTP deadline) produces the same wrapped error but should not
// be classified as step timeout.
func mapUploadContextError(ctx context.Context, uploadErr error, artifactName string) error {
	if errors.Is(uploadErr, context.DeadlineExceeded) && ctx.Err() == context.DeadlineExceeded {
		return ErrContextDeadlineExceeded
	}
	if errors.Is(uploadErr, context.Canceled) && ctx.Err() == context.Canceled {
		return ErrContextCanceled
	}
	return fmt.Errorf("uploading artifact %s: %w", artifactName, uploadErr)
}

// dirFingerprint returns a hex-encoded hash of a directory's file tree.
// It hashes each file's relative path and full contents so that any change
// — including overwrites that preserve size and modification time (e.g.
// cp -p) — produces a different fingerprint.
// Containment is enforced by os.OpenRoot; file types are verified via fstat
// on the opened fd to prevent blocking on a substituted FIFO.
// Internal file symlinks are resolved and their target content is hashed.
// Internal directory symlinks are skipped. External symlinks are rejected.
// Non-regular entries (FIFO, device, socket) are skipped with a log warning.
// An error is returned if any regular file cannot be read.
func dirFingerprint(dir string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", fmt.Errorf("opening artifact directory: %w", err)
	}
	defer root.Close()

	h := sha256.New()
	var walkErr error
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			walkErr = fmt.Errorf("walking %s: %w", path, err)
			return nil
		}
		if d.IsDir() {
			return nil
		}

		rel, _ := filepath.Rel(dir, path)

		if d.Type()&os.ModeSymlink != 0 {
			// root.Stat follows symlinks with kernel-enforced
			// containment: returns an error if the target escapes.
			targetInfo, statErr := root.Stat(rel)
			if statErr != nil {
				walkErr = fmt.Errorf("symlink %q: target is outside artifact directory or cannot be resolved: %w", rel, statErr)
				return nil
			}

			if targetInfo.IsDir() {
				slog.Warn("Skipping symlink to directory in artifact output directory", slog.String("path", rel))
				return nil
			}

			if !targetInfo.Mode().IsRegular() {
				slog.Warn("Skipping symlink to non-regular file in artifact output directory", slog.String("path", rel), slog.String("type", targetInfo.Mode().Type().String()))
				return nil
			}
		} else if !d.Type().IsRegular() {
			slog.Warn("Skipping non-regular file in artifact output directory", slog.String("path", rel), slog.String("type", d.Type().String()))
			return nil
		}

		// Open via root (containment) with O_NONBLOCK (won't block
		// if a FIFO was substituted), then fstat to verify regular.
		f, openErr := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if openErr != nil {
			walkErr = fmt.Errorf("opening %s: %w", path, openErr)
			return nil
		}
		defer f.Close()

		fi, fstatErr := f.Stat()
		if fstatErr != nil {
			walkErr = fmt.Errorf("stat %s: %w", path, fstatErr)
			return nil
		}
		if !fi.Mode().IsRegular() {
			slog.Warn("Skipping file: not regular after open",
				slog.String("path", rel), slog.String("type", fi.Mode().Type().String()))
			return nil
		}

		fmt.Fprintf(h, "%d\x00%s\x00%d\x00", len(rel), rel, fi.Size())
		n, copyErr := io.Copy(h, f)
		if copyErr != nil {
			walkErr = fmt.Errorf("reading %s: %w", path, copyErr)
			return nil
		}
		if n != fi.Size() {
			walkErr = fmt.Errorf("reading %s: file size changed from %d to %d bytes", path, fi.Size(), n)
			return nil
		}
		return nil
	})
	if walkErr != nil {
		return "", walkErr
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type inlineArtifactOutput struct {
	output ArtifactOutput
	index  int
	size   int
}

func (e Entrypointer) fitArtifactOutputs(ctx context.Context, output []result.RunResult, inlineOutputs []inlineArtifactOutput, pendingSize int, budget *InlineBudgetTracker, meta ArtifactMetadata) error {
	for _, candidate := range inlineOutputs {
		data, err := json.Marshal(output)
		if err != nil {
			return fmt.Errorf("marshalling artifact outputs: %w", err)
		}
		if len(data)+pendingSize <= termination.MaxContainerTerminationMessageLength {
			return nil
		}
		slog.Info("Inline artifact would overflow termination message, falling back to backend",
			slog.String("name", candidate.output.Name))
		av, err := UploadArtifact(ctx, candidate.output, e.ArtifactProvider, 0, nil, meta)
		if err != nil {
			return mapUploadContextError(ctx, err, candidate.output.Name)
		}
		value, err := json.Marshal(av)
		if err != nil {
			return fmt.Errorf("marshalling artifact value %s: %w", candidate.output.Name, err)
		}
		output[candidate.index].Value = string(value)
		if budget != nil {
			if err := budget.Refund(candidate.size); err != nil {
				return fmt.Errorf("refunding inline budget for artifact %s: %w", candidate.output.Name, err)
			}
		}
	}
	data, err := json.Marshal(output)
	if err != nil {
		return fmt.Errorf("marshalling artifact outputs: %w", err)
	}
	if !e.CompressTerminationMessage && len(data)+pendingSize > termination.MaxContainerTerminationMessageLength {
		return fmt.Errorf("artifact outputs and pending results require %d bytes, exceeding the %d-byte termination message limit",
			len(data)+pendingSize, termination.MaxContainerTerminationMessageLength)
	}
	return nil
}

// wouldOverflowTerminationMessage checks whether adding newEntry to the
// current output, combined with the estimated size of pending task/step
// results and provenance, would exceed the Kubernetes termination message limit.
func wouldOverflowTerminationMessage(output []result.RunResult, newEntry result.RunResult, pendingResultsSize int) bool {
	trial := make([]result.RunResult, len(output)+1)
	copy(trial, output)
	trial[len(output)] = newEntry
	data, err := json.Marshal(trial)
	if err != nil {
		return true
	}
	return len(data)+pendingResultsSize > termination.MaxContainerTerminationMessageLength
}

// estimatePendingResultsBytes pre-reads task and step result and provenance files and
// estimates how many bytes they will contribute to the termination message.
// This lets the artifact upload loop avoid inlining when the total message
// would overflow.
func (e Entrypointer) estimatePendingResultsBytes() (int, error) {
	total := 0
	resultPath := pipeline.DefaultResultPath
	if e.ResultsDirectory != "" {
		resultPath = e.ResultsDirectory
	}
	for _, name := range e.Results {
		if name == "" {
			continue
		}
		if data, err := os.ReadFile(filepath.Join(resultPath, name)); err == nil {
			entry := result.RunResult{Key: name, Value: string(data), ResultType: result.TaskRunResultType}
			if b, err := json.Marshal(entry); err == nil {
				total += len(b) + 1
			}
		}
	}
	stepResultPath := filepath.Join(e.StepMetadataDir, "results")
	if e.ResultsDirectory != "" {
		stepResultPath = e.ResultsDirectory
	}
	for _, name := range e.StepResults {
		if name == "" {
			continue
		}
		if data, err := os.ReadFile(filepath.Join(stepResultPath, name)); err == nil {
			entry := result.RunResult{Key: name, Value: string(data), ResultType: result.StepResultType}
			if b, err := json.Marshal(entry); err == nil {
				total += len(b) + 1
			}
		}
	}
	if e.ResultExtractionMethod == ResultExtractionMethodTerminationMessage {
		artifacts, err := e.readArtifactOutputs()
		if err != nil {
			return 0, err
		}
		for _, entry := range artifacts {
			data, err := json.Marshal(entry)
			if err != nil {
				return 0, fmt.Errorf("marshalling artifact provenance: %w", err)
			}
			total += len(data) + 1
		}
	}
	return total, nil
}

func replaceValue(regex *regexp.Regexp, src string, stepDir string, getValue func(string, string) (string, error)) (string, error) {
	matches := regex.FindAllStringSubmatch(src, -1)
	t := src
	for _, m := range matches {
		v, err := getValue(stepDir, m[0])
		if err != nil {
			return "", err
		}
		t = strings.ReplaceAll(t, m[0], v)
	}
	return t, nil
}
