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
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tektoncd/pipeline/pkg/apis/config"
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1/types"
	"github.com/tektoncd/pipeline/pkg/apis/pipeline/v1beta1"
	"github.com/tektoncd/pipeline/pkg/pod"
	"github.com/tektoncd/pipeline/pkg/result"
	"github.com/tektoncd/pipeline/pkg/spire"
	"github.com/tektoncd/pipeline/pkg/termination"
	"github.com/tektoncd/pipeline/test/diff"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/selection"
	"knative.dev/pkg/logging"
)

func TestEntrypointerFailures(t *testing.T) {
	for _, c := range []struct {
		desc, postFile string
		waitFiles      []string
		waiter         Waiter
		runner         Runner
		expectedError  string
		timeout        time.Duration
	}{{
		desc:          "failing runner with postFile",
		runner:        &fakeErrorRunner{},
		expectedError: "runner failed",
		postFile:      "foo",
		timeout:       time.Duration(0),
	}, {
		desc:          "failing waiter with no postFile",
		waitFiles:     []string{"foo"},
		waiter:        &fakeErrorWaiter{},
		expectedError: "waiter failed",
		timeout:       time.Duration(0),
	}, {
		desc:          "failing waiter with postFile",
		waitFiles:     []string{"foo"},
		waiter:        &fakeErrorWaiter{},
		expectedError: "waiter failed",
		postFile:      "bar",
		timeout:       time.Duration(0),
	}, {
		desc:          "negative timeout",
		runner:        &fakeErrorRunner{},
		timeout:       -10 * time.Second,
		expectedError: `negative timeout specified`,
	}, {
		desc:          "zero timeout string does not time out",
		runner:        &fakeZeroTimeoutRunner{},
		timeout:       time.Duration(0),
		expectedError: `runner failed`,
	}, {
		desc:          "timeout leads to runner",
		runner:        &fakeTimeoutRunner{},
		timeout:       1 * time.Millisecond,
		expectedError: `runner failed`,
	}} {
		t.Run(c.desc, func(t *testing.T) {
			fw := c.waiter
			if fw == nil {
				fw = &fakeWaiter{}
			}
			fr := c.runner
			if fr == nil {
				fr = &fakeRunner{}
			}
			fpw := &fakePostWriter{}
			terminationPath := "termination"
			if terminationFile, err := os.CreateTemp(t.TempDir(), "termination"); err != nil {
				t.Fatalf("unexpected error creating temporary termination file: %v", err)
			} else {
				terminationPath = terminationFile.Name()
				defer os.Remove(terminationFile.Name())
			}
			err := Entrypointer{
				Command:         []string{"echo", "some", "args"},
				WaitFiles:       c.waitFiles,
				PostFile:        c.postFile,
				Waiter:          fw,
				Runner:          fr,
				PostWriter:      fpw,
				TerminationPath: terminationPath,
				Timeout:         &c.timeout,
			}.Go()
			if err == nil {
				t.Fatalf("Entrypointer didn't fail")
			}
			if d := cmp.Diff(c.expectedError, err.Error()); d != "" {
				t.Errorf("Entrypointer error diff %s", diff.PrintWantGot(d))
			}

			if c.postFile != "" {
				if fpw.wrote == nil {
					t.Error("Wanted post file written, got nil")
				} else if *fpw.wrote != c.postFile+".err" {
					t.Errorf("Wrote post file %q, want %q", *fpw.wrote, c.postFile)
				}
			}
			if c.postFile == "" && fpw.wrote != nil {
				t.Errorf("Wrote post file when not required")
			}
		})
	}
}

func TestEntrypointer(t *testing.T) {
	for _, c := range []struct {
		desc, entrypoint, postFile, stepDir, stepDirLink string
		waitFiles, args                                  []string
		waitDebugFiles                                   []string
		breakpointOnFailure                              bool
		debugBeforeStep                                  bool
	}{{
		desc: "do nothing",
	}, {
		desc:       "just entrypoint",
		entrypoint: "echo",
	}, {
		desc:       "entrypoint and args",
		entrypoint: "echo", args: []string{"some", "args"},
	}, {
		desc: "just args",
		args: []string{"just", "args"},
	}, {
		desc:      "wait file",
		waitFiles: []string{"waitforme"},
	}, {
		desc:     "post file",
		postFile: "writeme",
		stepDir:  ".",
	}, {
		desc:       "all together now",
		entrypoint: "echo", args: []string{"some", "args"},
		waitFiles: []string{"waitforme"},
		postFile:  "writeme",
		stepDir:   ".",
	}, {
		desc:      "multiple wait files",
		waitFiles: []string{"waitforme", "metoo", "methree"},
	}, {
		desc:                "breakpointOnFailure to wait or not to wait ",
		breakpointOnFailure: true,
	}, {
		desc:            "breakpointBeforeStep to wait or not to wait",
		debugBeforeStep: true,
		waitFiles:       []string{"waitforme"},
		waitDebugFiles:  []string{".beforestepexit"},
	}, {
		desc:                "all breakpoints to wait or not to wait",
		breakpointOnFailure: true,
		debugBeforeStep:     true,
		waitFiles:           []string{"waitforme", ".beforestepexit"},
		waitDebugFiles:      []string{".beforestepexit"},
	}} {
		t.Run(c.desc, func(t *testing.T) {
			fw, fr, fpw := &fakeWaiter{}, &fakeRunner{}, &fakePostWriter{}
			timeout := time.Duration(0)
			terminationPath := "termination"
			if terminationFile, err := os.CreateTemp(t.TempDir(), "termination"); err != nil {
				t.Fatalf("unexpected error creating temporary termination file: %v", err)
			} else {
				terminationPath = terminationFile.Name()
				defer os.Remove(terminationFile.Name())
			}
			err := Entrypointer{
				Command:             append([]string{c.entrypoint}, c.args...),
				WaitFiles:           c.waitFiles,
				PostFile:            c.postFile,
				Waiter:              fw,
				Runner:              fr,
				PostWriter:          fpw,
				TerminationPath:     terminationPath,
				Timeout:             &timeout,
				BreakpointOnFailure: c.breakpointOnFailure,
				DebugBeforeStep:     c.debugBeforeStep,
				StepMetadataDir:     c.stepDir,
			}.Go()
			if err != nil {
				t.Fatalf("Entrypointer failed: %v", err)
			}
			_, err = os.Stat(filepath.Join(c.stepDir, "artifacts"))
			if err != nil {
				t.Fatalf("fail to stat artifacts dir: %v", err)
			}

			if len(c.waitFiles) > 0 {
				if fw.waited == nil {
					t.Error("Wanted waited file, got nil")
				} else if !reflect.DeepEqual(fw.waited, append(c.waitFiles, c.waitDebugFiles...)) {
					t.Errorf("Waited for %v, want %v", fw.waited, c.waitFiles)
				}
			}
			if len(c.waitFiles) == 0 && fw.waited != nil {
				t.Errorf("Waited for file when not required")
			}

			wantArgs := append([]string{c.entrypoint}, c.args...)
			if len(wantArgs) != 0 {
				if fr.args == nil {
					t.Error("Wanted command to be run, got nil")
				} else if !reflect.DeepEqual(*fr.args, wantArgs) {
					t.Errorf("Ran %s, want %s", *fr.args, wantArgs)
				}
			}
			if len(wantArgs) == 0 && c.args != nil {
				t.Errorf("Ran command when not required")
			}

			if c.postFile != "" {
				if fpw.wrote == nil {
					t.Error("Wanted post file written, got nil")
				} else if *fpw.wrote != c.postFile {
					t.Errorf("Wrote post file %q, want %q", *fpw.wrote, c.postFile)
				}

				if d := filepath.Dir(*fpw.wrote); d != c.stepDir {
					t.Errorf("Post file written to wrong directory %q, want %q", d, c.stepDir)
				}
			}
			if c.postFile == "" && fpw.wrote != nil {
				t.Errorf("Wrote post file when not required")
			}
			fileContents, err := os.ReadFile(terminationPath)
			if err == nil {
				var entries []result.RunResult
				if err := json.Unmarshal(fileContents, &entries); err == nil {
					found := false
					for _, result := range entries {
						if result.Key == "StartedAt" {
							found = true
							break
						}
					}
					if !found {
						t.Error("Didn't find the startedAt entry")
					}
				}
			} else if !os.IsNotExist(err) {
				t.Error("Wanted termination file written, got nil")
			}
			if err := os.Remove(terminationPath); err != nil {
				t.Errorf("Could not remove termination path: %s", err)
			}
		})
	}
}

func TestCheckForBreakpointOnFailure(t *testing.T) {
	testCases := []struct {
		name                string
		breakpointOnFailure bool
	}{
		{
			name:                "set breakpoint on failure and exit with code 0",
			breakpointOnFailure: true,
		},
		{
			name:                "unset breakpoint on failure",
			breakpointOnFailure: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tmp, err := os.CreateTemp(t.TempDir(), "1*.breakpoint")
			if err != nil {
				t.Fatalf("error while creating temp file for testing exit code written by breakpoint")
			}
			breakpointFile, err := os.Create(tmp.Name() + breakpointExitSuffix)
			if err != nil {
				t.Fatalf("failed to create breakpoint waiting file, err: %v", err)
			}
			// write exit code to file
			if err = os.WriteFile(breakpointFile.Name(), []byte("0"), 0o700); err != nil {
				t.Fatalf("failed writing to temp file create temp file for testing exit code written by breakpoint, err: %v", err)
			}
			e := Entrypointer{
				BreakpointOnFailure: tc.breakpointOnFailure,
				PostFile:            tmp.Name(),
				Waiter:              &fakeWaiter{},
			}
			defer func() {
				recover()
			}()
			e.CheckForBreakpointOnFailure()
		})
	}
}

func TestReadResultsFromDisk(t *testing.T) {
	for _, c := range []struct {
		desc          string
		results       []string
		resultContent []v1beta1.ResultValue
		resultType    result.ResultType
		want          []result.RunResult
	}{
		{
			desc:          "read string result file",
			results:       []string{"results"},
			resultContent: []v1beta1.ResultValue{*v1beta1.NewStructuredValues("hello world")},
			resultType:    result.TaskRunResultType,
			want: []result.RunResult{
				{
					Value:      `"hello world"`,
					ResultType: 1,
				},
			},
		}, {
			desc:          "read array result file",
			results:       []string{"results"},
			resultContent: []v1beta1.ResultValue{*v1beta1.NewStructuredValues("hello", "world")},
			resultType:    result.TaskRunResultType,
			want: []result.RunResult{
				{
					Value:      `["hello","world"]`,
					ResultType: 1,
				},
			},
		}, {
			desc:          "read string and array result files",
			results:       []string{"resultsArray", "resultsString"},
			resultContent: []v1beta1.ResultValue{*v1beta1.NewStructuredValues("hello", "world"), *v1beta1.NewStructuredValues("hello world")},
			resultType:    result.TaskRunResultType,
			want: []result.RunResult{
				{
					Value:      `["hello","world"]`,
					ResultType: 1,
				},
				{
					Value:      `"hello world"`,
					ResultType: 1,
				},
			},
		}, {
			desc:          "read string step result file",
			results:       []string{"results"},
			resultContent: []v1beta1.ResultValue{*v1beta1.NewStructuredValues("hello world")},
			resultType:    result.StepResultType,
			want: []result.RunResult{
				{
					Value:      `"hello world"`,
					ResultType: 4,
				},
			},
		}, {
			desc:          "read array step result file",
			results:       []string{"results"},
			resultContent: []v1beta1.ResultValue{*v1beta1.NewStructuredValues("hello", "world")},
			resultType:    result.StepResultType,
			want: []result.RunResult{
				{
					Value:      `["hello","world"]`,
					ResultType: 4,
				},
			},
		}, {
			desc:          "read string and array step result files",
			results:       []string{"resultsArray", "resultsString"},
			resultContent: []v1beta1.ResultValue{*v1beta1.NewStructuredValues("hello", "world"), *v1beta1.NewStructuredValues("hello world")},
			resultType:    result.StepResultType,
			want: []result.RunResult{
				{
					Value:      `["hello","world"]`,
					ResultType: 4,
				},
				{
					Value:      `"hello world"`,
					ResultType: 4,
				},
			},
		},
	} {
		t.Run(c.desc, func(t *testing.T) {
			ctx := t.Context()
			terminationPath := "termination"
			if terminationFile, err := os.CreateTemp(t.TempDir(), "termination"); err != nil {
				t.Fatalf("unexpected error creating temporary termination file: %v", err)
			} else {
				terminationPath = terminationFile.Name()
				defer os.Remove(terminationFile.Name())
			}
			resultsFilePath := []string{}
			for i, r := range c.results {
				if resultsFile, err := os.CreateTemp(t.TempDir(), r); err != nil {
					t.Fatalf("unexpected error creating temporary termination file: %v", err)
				} else {
					resultName := resultsFile.Name()
					c.want[i].Key = resultName
					resultsFilePath = append(resultsFilePath, resultName)
					d, err := json.Marshal(c.resultContent[i])
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(resultName, d, 0o777); err != nil {
						t.Fatal(err)
					}
					defer os.Remove(resultName)
				}
			}

			e := Entrypointer{
				Results:                resultsFilePath,
				StepResults:            resultsFilePath,
				TerminationPath:        terminationPath,
				ResultExtractionMethod: config.ResultExtractionMethodTerminationMessage,
			}
			if err := e.readResultsFromDisk(ctx, "", c.resultType); err != nil {
				t.Fatal(err)
			}
			msg, err := os.ReadFile(terminationPath)
			if err != nil {
				t.Fatal(err)
			}
			logger, _ := logging.NewLogger("", "status")
			got, _ := termination.ParseMessage(logger, string(msg))
			for _, g := range got {
				v := v1beta1.ResultValue{}
				v.UnmarshalJSON([]byte(g.Value))
			}
			if d := cmp.Diff(got, c.want); d != "" {
				t.Fatalf("Diff(-want,+got): %v", d)
			}
		})
	}
}

func TestEntrypointer_ReadBreakpointExitCodeFromDisk(t *testing.T) {
	expectedExitCode := 1
	// setup test
	tmp, err := os.CreateTemp(t.TempDir(), "1*.err")
	if err != nil {
		t.Errorf("error while creating temp file for testing exit code written by breakpoint")
	}
	// write exit code to file
	if err = os.WriteFile(tmp.Name(), []byte(strconv.Itoa(expectedExitCode)), 0o700); err != nil {
		t.Errorf("error while writing to temp file create temp file for testing exit code written by breakpoint")
	}
	e := Entrypointer{}
	// test reading the exit code from error waitfile
	actualExitCode, err := e.BreakpointExitCode(tmp.Name())
	if actualExitCode != expectedExitCode {
		t.Errorf("error while parsing exit code. want %d , got %d", expectedExitCode, actualExitCode)
	}
}

func TestEntrypointer_OnError(t *testing.T) {
	for _, c := range []struct {
		desc, postFile, onError string
		runner                  Runner
		expectedError           bool
		debugBeforeStep         bool
	}{{
		desc:          "the step is exiting with 1, ignore the step error when onError is set to continue",
		runner:        &fakeExitErrorRunner{},
		postFile:      "step-one",
		onError:       ContinueOnError,
		expectedError: true,
	}, {
		desc:          "the step is exiting with 0, ignore the step error irrespective of no error with onError set to continue",
		runner:        &fakeRunner{},
		postFile:      "step-one",
		onError:       ContinueOnError,
		expectedError: false,
	}, {
		desc:          "the step is exiting with 1, treat the step error as failure with onError set to stopAndFail",
		runner:        &fakeExitErrorRunner{},
		expectedError: true,
		postFile:      "step-one",
		onError:       FailOnError,
	}, {
		desc:          "the step is exiting with 0, treat the step error (but there is none) as failure with onError set to stopAndFail",
		runner:        &fakeRunner{},
		postFile:      "step-one",
		onError:       FailOnError,
		expectedError: false,
	}, {
		desc:          "the step is exiting with 1, continue and preserve the step error when onError is set to continueAndFail",
		runner:        &fakeExitErrorRunner{},
		postFile:      "step-one",
		onError:       ContinueAndFailOnError,
		expectedError: true,
	}, {
		desc:          "the step is exiting with 0, succeed when onError is set to continueAndFail",
		runner:        &fakeRunner{},
		postFile:      "step-one",
		onError:       ContinueAndFailOnError,
		expectedError: false,
	}, {
		desc:            "the step set debug before step, and before step breakpoint fail-continue",
		runner:          &fakeRunner{},
		postFile:        "step-one",
		onError:         errDebugBeforeStep.Error(),
		debugBeforeStep: true,
		expectedError:   true,
	}} {
		t.Run(c.desc, func(t *testing.T) {
			fpw := &fakePostWriter{}
			terminationPath := "termination"
			if terminationFile, err := os.CreateTemp(t.TempDir(), "termination"); err != nil {
				t.Fatalf("unexpected error creating temporary termination file: %v", err)
			} else {
				terminationPath = terminationFile.Name()
				defer os.Remove(terminationFile.Name())
			}
			entry := Entrypointer{
				Command:         []string{"echo", "some", "args"},
				WaitFiles:       []string{},
				PostFile:        c.postFile,
				Waiter:          &fakeWaiter{},
				Runner:          c.runner,
				PostWriter:      fpw,
				TerminationPath: terminationPath,
				OnError:         c.onError,
				DebugBeforeStep: c.debugBeforeStep,
			}
			if c.expectedError && (c.debugBeforeStep) {
				entry.Waiter = &fakeErrorWaiter{}
			}
			err := entry.Go()

			if c.expectedError && err == nil {
				t.Fatalf("Entrypointer didn't fail")
			}

			if c.expectedError && (c.debugBeforeStep) {
				if err.Error() != c.onError {
					t.Errorf("breakpoint fail-continue, want err: %s but got: %s", c.onError, err.Error())
				}
			}

			if c.onError == ContinueOnError {
				switch {
				case fpw.wrote == nil:
					t.Error("Wanted post file written, got nil")
				case fpw.exitCodeFile == nil:
					t.Error("Wanted exitCode file written, got nil")
				case *fpw.wrote != c.postFile:
					t.Errorf("Wrote post file %q, want %q", *fpw.wrote, c.postFile)
				case *fpw.exitCodeFile != "exitCode":
					t.Errorf("Wrote exitCode file %q, want %q", *fpw.exitCodeFile, "exitCode")
				case c.expectedError && *fpw.exitCode == "0":
					t.Errorf("Wrote zero exit code but want non-zero when expecting an error")
				}
			}

			if c.onError == FailOnError {
				switch {
				case fpw.wrote == nil:
					t.Error("Wanted post file written, got nil")
				case c.expectedError && *fpw.wrote != c.postFile+".err":
					t.Errorf("Wrote post file %q, want %q", *fpw.wrote, c.postFile+".err")
				}
			}

			if c.onError == ContinueAndFailOnError {
				switch {
				case fpw.wrote == nil:
					t.Error("Wanted post file written, got nil")
				case fpw.exitCodeFile == nil:
					t.Error("Wanted exitCode file written, got nil")
				case *fpw.wrote != c.postFile:
					t.Errorf("Wrote post file %q, want %q", *fpw.wrote, c.postFile)
				case *fpw.exitCodeFile != "exitCode":
					t.Errorf("Wrote exitCode file %q, want %q", *fpw.exitCodeFile, "exitCode")
				case c.expectedError && *fpw.exitCode == "0":
					t.Errorf("Wrote zero exit code but want non-zero when expecting an error")
				}
			}
		})
	}
}

func TestEntrypointerResults(t *testing.T) {
	for _, c := range []struct {
		desc, entrypoint, postFile, stepDir, stepDirLink string
		waitFiles, args                                  []string
		resultsToWrite                                   map[string]string
		resultsOverride                                  []string
		breakpointOnFailure                              bool
		sign                                             bool
		signVerify                                       bool
	}{{
		desc: "do nothing",
	}, {
		desc:       "no results",
		entrypoint: "echo",
	}, {
		desc:       "write single result",
		entrypoint: "echo",
		resultsToWrite: map[string]string{
			"foo": "abc",
		},
	}, {
		desc:       "write single step result",
		entrypoint: "echo",
		resultsToWrite: map[string]string{
			"foo": "abc",
		},
	}, {
		desc:       "write multiple result",
		entrypoint: "echo",
		resultsToWrite: map[string]string{
			"foo": "abc",
			"bar": "def",
		},
	}, {
		// These next two tests show that if not results are defined in the entrypointer, then no signature is produced
		// indicating that no signature was created. However, it is important to note that results were defined,
		// but no results were created, that signature is still produced.
		desc:       "no results signed",
		entrypoint: "echo",
		sign:       true,
		signVerify: false,
	}, {
		desc:            "defined results but no results produced signed",
		entrypoint:      "echo",
		resultsOverride: []string{"foo"},
		sign:            true,
		signVerify:      true,
	}, {
		desc:       "write single result",
		entrypoint: "echo",
		resultsToWrite: map[string]string{
			"foo": "abc",
		},
		sign:       true,
		signVerify: true,
	}, {
		desc:       "write multiple result",
		entrypoint: "echo",
		resultsToWrite: map[string]string{
			"foo": "abc",
			"bar": "def",
		},
		sign:       true,
		signVerify: true,
	}, {
		desc:       "write n/m results",
		entrypoint: "echo",
		resultsToWrite: map[string]string{
			"foo": "abc",
		},
		resultsOverride: []string{"foo", "bar"},
		sign:            true,
		signVerify:      true,
	}} {
		t.Run(c.desc, func(t *testing.T) {
			ctx := t.Context()
			fw, fpw := &fakeWaiter{}, &fakePostWriter{}
			var fr Runner = &fakeRunner{}
			timeout := time.Duration(0)
			terminationPath := "termination"
			if terminationFile, err := os.CreateTemp(t.TempDir(), "termination"); err != nil {
				t.Fatalf("unexpected error creating temporary termination file: %v", err)
			} else {
				terminationPath = terminationFile.Name()
				defer os.Remove(terminationFile.Name())
			}

			resultsDir := t.TempDir()
			var results []string
			if c.resultsToWrite != nil {
				tmpResultsToWrite := map[string]string{}
				for k, v := range c.resultsToWrite {
					resultFile := path.Join(resultsDir, k)
					tmpResultsToWrite[resultFile] = v
					results = append(results, k)
				}

				fr = &fakeResultsWriter{
					resultsToWrite: tmpResultsToWrite,
				}
			}

			signClient, verifyClient, tr := getMockSpireClient(ctx)
			if !c.sign {
				signClient = nil
			}

			if c.resultsOverride != nil {
				results = c.resultsOverride
			}

			err := Entrypointer{
				Command:                append([]string{c.entrypoint}, c.args...),
				WaitFiles:              c.waitFiles,
				PostFile:               c.postFile,
				Waiter:                 fw,
				Runner:                 fr,
				PostWriter:             fpw,
				Results:                results,
				StepResults:            results,
				ResultsDirectory:       resultsDir,
				ResultExtractionMethod: config.ResultExtractionMethodTerminationMessage,
				TerminationPath:        terminationPath,
				Timeout:                &timeout,
				BreakpointOnFailure:    c.breakpointOnFailure,
				StepMetadataDir:        c.stepDir,
				SpireWorkloadAPI:       signClient,
			}.Go()
			if err != nil {
				t.Fatalf("Entrypointer failed: %v", err)
			}

			fileContents, err := os.ReadFile(terminationPath)
			if err == nil {
				resultCheck := map[string]bool{}
				var entries []result.RunResult
				if err := json.Unmarshal(fileContents, &entries); err != nil {
					t.Fatalf("failed to unmarshal results: %v", err)
				}

				for _, result := range entries {
					if _, ok := c.resultsToWrite[result.Key]; ok {
						if c.resultsToWrite[result.Key] == result.Value {
							resultCheck[result.Key] = true
						} else {
							t.Errorf("expected result (%v) to have value %v, got %v", result.Key, result.Value, c.resultsToWrite[result.Key])
						}
					}
				}

				if len(resultCheck) != len(c.resultsToWrite) {
					t.Error("number of results matching did not add up")
				}

				// Check signature
				verified := verifyClient.VerifyTaskRunResults(ctx, entries, tr) == nil
				if verified != c.signVerify {
					t.Errorf("expected signature verify result %v, got %v", c.signVerify, verified)
				}
			} else if !os.IsNotExist(err) {
				t.Error("Wanted termination file written, got nil")
			}
			if err := os.Remove(terminationPath); err != nil {
				t.Errorf("Could not remove termination path: %s", err)
			}
		})
	}
}

func Test_waitingCancellation(t *testing.T) {
	testCases := []struct {
		name         string
		expectCtxErr error
	}{
		{
			name:         "stopOnCancel is true and want context canceled",
			expectCtxErr: context.Canceled,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			fw := &fakeWaiter{}
			err := Entrypointer{
				Waiter: fw,
			}.waitingCancellation(ctx, cancel)
			if err != nil {
				t.Fatalf("Entrypointer waitingCancellation failed: %v", err)
			}
			if tc.expectCtxErr != nil && !errors.Is(ctx.Err(), tc.expectCtxErr) {
				t.Errorf("expected context error %v, got %v", tc.expectCtxErr, ctx.Err())
			}
		})
	}
}

func TestEntrypointerStopOnCancel(t *testing.T) {
	testCases := []struct {
		name                   string
		runningDuration        time.Duration
		waitingDuration        time.Duration
		runningWaitingDuration time.Duration
		expectError            error
	}{
		{
			name:                   "generally running, expect no error",
			runningDuration:        1 * time.Second,
			runningWaitingDuration: 1 * time.Second,
			waitingDuration:        2 * time.Second,
			expectError:            nil,
		},
		{
			name:                   "context canceled during running, expect context canceled error",
			runningDuration:        2 * time.Second,
			runningWaitingDuration: 2 * time.Second,
			waitingDuration:        1 * time.Second,
			expectError:            ErrContextCanceled,
		},
		{
			name:                   "time exceeded during running, expect context deadline exceeded error",
			runningDuration:        2 * time.Second,
			runningWaitingDuration: 1 * time.Second,
			waitingDuration:        1 * time.Second,
			expectError:            ErrContextDeadlineExceeded,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			terminationPath := "termination"
			if terminationFile, err := os.CreateTemp(t.TempDir(), "termination"); err != nil {
				t.Fatalf("unexpected error creating temporary termination file: %v", err)
			} else {
				terminationPath = terminationFile.Name()
				defer os.Remove(terminationFile.Name())
			}
			fw := &fakeWaiter{waitCancelDuration: tc.waitingDuration}
			fr := &fakeLongRunner{runningDuration: tc.runningDuration, waitingDuration: tc.runningWaitingDuration}
			fp := &fakePostWriter{}
			err := Entrypointer{
				Waiter:          fw,
				Runner:          fr,
				PostWriter:      fp,
				TerminationPath: terminationPath,
			}.Go()
			if !errors.Is(err, tc.expectError) {
				t.Errorf("expected error %v, got %v", tc.expectError, err)
			}
		})
	}
}

func TestApplyStepResultSubstitutions_Env(t *testing.T) {
	testCases := []struct {
		name       string
		stepName   string
		resultName string
		result     string
		envValue   string
		want       string
		wantErr    bool
	}{
		{
			name:       "string param",
			stepName:   "foo",
			resultName: "res",
			result:     "Hello",
			envValue:   "$(steps.foo.results.res)",
			want:       "Hello",
			wantErr:    false,
		},
		{
			name:       "array param",
			stepName:   "foo",
			resultName: "res",
			result:     "[\"Hello\",\"World\"]",
			envValue:   "$(steps.foo.results.res[1])",
			want:       "World",
			wantErr:    false,
		},
		{
			name:       "object param",
			stepName:   "foo",
			resultName: "res",
			result:     "{\"hello\":\"World\"}",
			envValue:   "$(steps.foo.results.res.hello)",
			want:       "World",
			wantErr:    false,
		},
		{
			name:       "interpolation multiple matches",
			stepName:   "foo",
			resultName: "res",
			result:     `{"first":"hello", "second":"world"}`,
			envValue:   "$(steps.foo.results.res.first)-$(steps.foo.results.res.second)",
			want:       "hello-world",
			wantErr:    false,
		},
		{
			name:       "string param that looks like an empty array",
			stepName:   "foo",
			resultName: "res",
			result:     "[]",
			envValue:   "$(steps.foo.results.res)",
			want:       "[]",
			wantErr:    false,
		},
		{
			name:       "string param that looks like an object",
			stepName:   "foo",
			resultName: "res",
			result:     `{"hello":"World"}`,
			envValue:   "$(steps.foo.results.res)",
			want:       `{"hello":"World"}`,
			wantErr:    false,
		},
		// A reference without an index or a key substitutes the file contents verbatim.
		// The two cases below used to be JSON decoded, so they are pinned here to keep
		// the change deliberate: quotes and escapes are no longer interpreted.
		{
			name:       "string param holding a quoted json string",
			stepName:   "foo",
			resultName: "res",
			result:     `"hello"`,
			envValue:   "$(steps.foo.results.res)",
			want:       `"hello"`,
			wantErr:    false,
		},
		{
			name:       "array param without an index",
			stepName:   "foo",
			resultName: "res",
			result:     `["Hello","World"]`,
			envValue:   "$(steps.foo.results.res)",
			want:       `["Hello","World"]`,
			wantErr:    false,
		},
		{
			name:       "bad-result-format",
			stepName:   "foo",
			resultName: "res",
			result:     "{\"hello\":\"World\"}",
			envValue:   "echo $(steps.foo.results.res.hello.bar)",
			want:       "echo $(steps.foo.results.res.hello.bar)",
			wantErr:    true,
		},
	}
	stepDir := t.TempDir()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resultPath := filepath.Join(stepDir, pod.GetContainerName(tc.stepName), "results")
			err := os.MkdirAll(resultPath, 0o750)
			if err != nil {
				log.Fatal(err)
			}
			resultFile := filepath.Join(resultPath, tc.resultName)
			err = os.WriteFile(resultFile, []byte(tc.result), 0o666)
			if err != nil {
				log.Fatal(err)
			}
			t.Setenv("FOO", tc.envValue)
			e := Entrypointer{
				Command: []string{},
			}
			err = e.applyStepResultSubstitutions(stepDir)
			if tc.wantErr == false && err != nil {
				t.Fatalf("Did not expect and error but got: %v", err)
			} else if tc.wantErr == true && err == nil {
				t.Fatalf("Expected and error but did not get any.")
			}
			got := os.Getenv("FOO")
			if got != tc.want {
				t.Errorf("applyStepResultSubstitutions(): got %v; want %v", got, tc.want)
			}
		})
	}
}

func TestApplyStepResultSubstitutions_Command(t *testing.T) {
	testCases := []struct {
		name       string
		stepName   string
		resultName string
		result     string
		command    []string
		want       []string
		wantErr    bool
	}{
		{
			name:       "string param",
			stepName:   "foo",
			resultName: "res1",
			result:     "Hello",
			command:    []string{"$(steps.foo.results.res1)"},
			want:       []string{"Hello"},
			wantErr:    false,
		}, {
			name:       "array param",
			stepName:   "foo",
			resultName: "res",
			result:     "[\"Hello\",\"World\"]",
			command:    []string{"$(steps.foo.results.res[1])"},
			want:       []string{"World"},
			wantErr:    false,
		}, {
			name:       "array param no index",
			stepName:   "foo",
			resultName: "res",
			result:     "[\"Hello\",\"World\"]",
			command:    []string{"start", "$(steps.foo.results.res[*])", "stop"},
			want:       []string{"start", "Hello", "World", "stop"},
			wantErr:    false,
		}, {
			name:       "object param",
			stepName:   "foo",
			resultName: "res",
			result:     "{\"hello\":\"World\"}",
			command:    []string{"$(steps.foo.results.res.hello)"},
			want:       []string{"World"},
			wantErr:    false,
		}, {
			name:       "bad-result-format",
			stepName:   "foo",
			resultName: "res",
			result:     "{\"hello\":\"World\"}",
			command:    []string{"echo $(steps.foo.results.res.hello.bar)"},
			want:       []string{"echo $(steps.foo.results.res.hello.bar)"},
			wantErr:    true,
		}, {
			name:       "array param no index, with extra string",
			stepName:   "foo",
			resultName: "res",
			result:     "[\"Hello\",\"World\"]",
			command:    []string{"start", "$(steps.foo.results.res[*])bbb", "stop"},
			want:       []string{"start", "$(steps.foo.results.res[*])bbb", "stop"},
			wantErr:    true,
		}, {
			name:       "array param, multiple matches",
			stepName:   "foo",
			resultName: "res",
			result:     "[\"Hello\",\"World\"]",
			command:    []string{"$(steps.foo.results.res[0])-$(steps.foo.results.res[1])"},
			want:       []string{"Hello-World"},
			wantErr:    false,
		}, {
			name:       "object param, multiple matches",
			stepName:   "foo",
			resultName: "res",
			result:     `{"first":"hello", "second":"world"}`,
			command:    []string{"$(steps.foo.results.res.first)-$(steps.foo.results.res.second)"},
			want:       []string{"hello-world"},
			wantErr:    false,
		},
	}
	stepDir := t.TempDir()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resultPath := filepath.Join(stepDir, pod.GetContainerName(tc.stepName), "results")
			err := os.MkdirAll(resultPath, 0o750)
			if err != nil {
				log.Fatal(err)
			}
			resultFile := filepath.Join(resultPath, tc.resultName)
			err = os.WriteFile(resultFile, []byte(tc.result), 0o666)
			if err != nil {
				log.Fatal(err)
			}
			e := Entrypointer{
				Command: tc.command,
			}
			err = e.applyStepResultSubstitutions(stepDir)
			if tc.wantErr == false && err != nil {
				t.Fatalf("Did not expect and error but got: %v", err)
			} else if tc.wantErr == true && err == nil {
				t.Fatalf("Expected and error but did not get any.")
			}
			got := e.Command
			if d := cmp.Diff(tc.want, got); d != "" {
				t.Errorf("Entrypointer error diff %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestApplyStepWhenSubstitutions_Input(t *testing.T) {
	testCases := []struct {
		name       string
		stepName   string
		resultName string
		result     string
		want       v1.StepWhenExpressions
		when       v1.StepWhenExpressions
		wantErr    bool
	}{{
		name:       "string param",
		stepName:   "foo",
		resultName: "res",
		result:     "Hello",
		when:       v1.StepWhenExpressions{{Input: "$(steps.foo.results.res)"}},
		want:       v1.StepWhenExpressions{{Input: "Hello"}},
		wantErr:    false,
	}, {
		name:       "array param",
		stepName:   "foo",
		resultName: "res",
		result:     "[\"Hello\",\"World\"]",
		when:       v1.StepWhenExpressions{{Input: "$(steps.foo.results.res[1])"}},
		want:       v1.StepWhenExpressions{{Input: "World"}},
		wantErr:    false,
	}, {
		name:       "object param",
		stepName:   "foo",
		resultName: "res",
		result:     "{\"hello\":\"World\"}",
		when:       v1.StepWhenExpressions{{Input: "$(steps.foo.results.res.hello)"}},
		want:       v1.StepWhenExpressions{{Input: "World"}},
		wantErr:    false,
	}, {
		name:       "bad-result-format",
		stepName:   "foo",
		resultName: "res",
		result:     "{\"hello\":\"World\"}",
		when:       v1.StepWhenExpressions{{Input: "$(steps.foo.results.res.hello.bar)"}},
		want:       v1.StepWhenExpressions{{Input: "$(steps.foo.results.res.hello.bar)"}},
		wantErr:    true,
	}, {
		name:       "string param that looks like an empty array",
		stepName:   "foo",
		resultName: "res",
		result:     "[]",
		when:       v1.StepWhenExpressions{{Input: "$(steps.foo.results.res)", Operator: selection.NotIn, Values: []string{"[]"}}},
		want:       v1.StepWhenExpressions{{Input: "[]", Operator: selection.NotIn, Values: []string{"[]"}}},
		wantErr:    false,
	}}
	stepDir := t.TempDir()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resultPath := filepath.Join(stepDir, pod.GetContainerName(tc.stepName), "results")
			err := os.MkdirAll(resultPath, 0o750)
			if err != nil {
				log.Fatal(err)
			}
			resultFile := filepath.Join(resultPath, tc.resultName)
			err = os.WriteFile(resultFile, []byte(tc.result), 0o666)
			if err != nil {
				log.Fatal(err)
			}
			e := Entrypointer{
				Command:             []string{},
				StepWhenExpressions: tc.when,
			}
			err = e.applyStepResultSubstitutions(stepDir)
			if tc.wantErr == false && err != nil {
				t.Fatalf("Did not expect and error but got: %v", err)
			} else if tc.wantErr == true && err == nil {
				t.Fatalf("Expected and error but did not get any.")
			}
			got := e.StepWhenExpressions
			if d := cmp.Diff(got, tc.want); d != "" {
				t.Errorf("applyStepResultSubstitutions(): got %v; want %v", got, tc.want)
			}
		})
	}
}

func TestApplyStepWhenSubstitutions_CEL(t *testing.T) {
	testCases := []struct {
		name       string
		stepName   string
		resultName string
		result     string
		want       v1.StepWhenExpressions
		when       v1.StepWhenExpressions
		wantErr    bool
	}{{
		name:       "string param",
		stepName:   "foo",
		resultName: "res",
		result:     "Hello",
		when:       v1.StepWhenExpressions{{CEL: "$(steps.foo.results.res)"}},
		want:       v1.StepWhenExpressions{{CEL: "Hello"}},
		wantErr:    false,
	}, {
		name:       "array param",
		stepName:   "foo",
		resultName: "res",
		result:     "[\"Hello\",\"World\"]",
		when:       v1.StepWhenExpressions{{CEL: "$(steps.foo.results.res[1])"}},
		want:       v1.StepWhenExpressions{{CEL: "World"}},
		wantErr:    false,
	}, {
		name:       "object param",
		stepName:   "foo",
		resultName: "res",
		result:     "{\"hello\":\"World\"}",
		when:       v1.StepWhenExpressions{{CEL: "$(steps.foo.results.res.hello)"}},
		want:       v1.StepWhenExpressions{{CEL: "World"}},
		wantErr:    false,
	}, {
		name:       "bad-result-format",
		stepName:   "foo",
		resultName: "res",
		result:     "{\"hello\":\"World\"}",
		when:       v1.StepWhenExpressions{{CEL: "$(steps.foo.results.res.hello.bar)"}},
		want:       v1.StepWhenExpressions{{CEL: "$(steps.foo.results.res.hello.bar)"}},
		wantErr:    true,
	}}
	stepDir := t.TempDir()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resultPath := filepath.Join(stepDir, pod.GetContainerName(tc.stepName), "results")
			err := os.MkdirAll(resultPath, 0o750)
			if err != nil {
				log.Fatal(err)
			}
			resultFile := filepath.Join(resultPath, tc.resultName)
			err = os.WriteFile(resultFile, []byte(tc.result), 0o666)
			if err != nil {
				log.Fatal(err)
			}
			e := Entrypointer{
				Command:             []string{},
				StepWhenExpressions: tc.when,
			}
			err = e.applyStepResultSubstitutions(stepDir)
			if tc.wantErr == false && err != nil {
				t.Fatalf("Did not expect and error but got: %v", err)
			} else if tc.wantErr == true && err == nil {
				t.Fatalf("Expected and error but did not get any.")
			}
			got := e.StepWhenExpressions
			if d := cmp.Diff(got, tc.want); d != "" {
				t.Errorf("applyStepResultSubstitutions(): got %v; want %v", got, tc.want)
			}
		})
	}
}

func TestApplyStepWhenSubstitutions_Values(t *testing.T) {
	testCases := []struct {
		name       string
		stepName   string
		resultName string
		result     string
		want       v1.StepWhenExpressions
		when       v1.StepWhenExpressions
		wantErr    bool
	}{
		{
			name:       "string param",
			stepName:   "foo",
			resultName: "res",
			result:     "Hello",
			when:       v1.StepWhenExpressions{{Values: []string{"$(steps.foo.results.res)"}}},
			want:       v1.StepWhenExpressions{{Values: []string{"Hello"}}},
			wantErr:    false,
		},
		{
			name:       "array param, reference an element",
			stepName:   "foo",
			resultName: "res",
			result:     "[\"Hello\",\"World\"]",
			when:       v1.StepWhenExpressions{{Values: []string{"$(steps.foo.results.res[1])"}}},
			want:       v1.StepWhenExpressions{{Values: []string{"World"}}},
			wantErr:    false,
		},
		{
			name:       "array param, reference whole array",
			stepName:   "foo",
			resultName: "res",
			result:     "[\"Hello\",\"World\"]",
			when:       v1.StepWhenExpressions{{Values: []string{"$(steps.foo.results.res[*])"}}},
			want:       v1.StepWhenExpressions{{Values: []string{"Hello", "World"}}},
			wantErr:    false,
		},
		{
			name:       "array param, reference whole array with concatenation, error",
			stepName:   "foo",
			resultName: "res",
			result:     "[\"Hello\",\"World\"]",
			when:       v1.StepWhenExpressions{{Values: []string{"$(steps.foo.results.res[*])1"}}},
			want:       v1.StepWhenExpressions{{Values: []string{"$(steps.foo.results.res[*])1"}}},
			wantErr:    true,
		},
		{
			name:       "object param",
			stepName:   "foo",
			resultName: "res",
			result:     "{\"hello\":\"World\"}",
			when:       v1.StepWhenExpressions{{Values: []string{"$(steps.foo.results.res.hello)"}}},
			want:       v1.StepWhenExpressions{{Values: []string{"World"}}},
			wantErr:    false,
		},
		{
			name:       "bad-result-format",
			stepName:   "foo",
			resultName: "res",
			result:     "{\"hello\":\"World\"}",
			when:       v1.StepWhenExpressions{{Values: []string{"$(steps.foo.results.res.hello.bar)"}}},
			want:       v1.StepWhenExpressions{{Values: []string{"$(steps.foo.results.res.hello.bar)"}}},
			wantErr:    true,
		},
	}
	stepDir := t.TempDir()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resultPath := filepath.Join(stepDir, pod.GetContainerName(tc.stepName), "results")
			err := os.MkdirAll(resultPath, 0o750)
			if err != nil {
				log.Fatal(err)
			}
			resultFile := filepath.Join(resultPath, tc.resultName)
			err = os.WriteFile(resultFile, []byte(tc.result), 0o666)
			if err != nil {
				log.Fatal(err)
			}
			e := Entrypointer{
				Command:             []string{},
				StepWhenExpressions: tc.when,
			}
			err = e.applyStepResultSubstitutions(stepDir)
			if tc.wantErr == false && err != nil {
				t.Fatalf("Did not expect and error but got: %v", err)
			} else if tc.wantErr == true && err == nil {
				t.Fatalf("Expected and error but did not get any.")
			}
			got := e.StepWhenExpressions
			if d := cmp.Diff(got, tc.want); d != "" {
				t.Errorf("applyStepResultSubstitutions(): got %v; want %v", got, tc.want)
			}
		})
	}
}

func TestAllowExec(t *testing.T) {
	tests := []struct {
		name            string
		whenExpressions v1.StepWhenExpressions
		expected        bool
		wantErr         bool
	}{
		{
			name: "in expression",
			whenExpressions: v1.StepWhenExpressions{
				{
					Input:    "foo",
					Operator: selection.In,
					Values:   []string{"foo", "bar"},
				},
			},
			expected: true,
		},
		{
			name: "notin expression",
			whenExpressions: v1.StepWhenExpressions{
				{
					Input:    "foobar",
					Operator: selection.NotIn,
					Values:   []string{"foobar"},
				},
			},
			expected: false,
		},
		{
			name: "multiple expressions - false",
			whenExpressions: v1.StepWhenExpressions{
				{
					Input:    "foobar",
					Operator: selection.In,
					Values:   []string{"foobar"},
				}, {
					Input:    "foo",
					Operator: selection.In,
					Values:   []string{"bar"},
				},
			},
			expected: false,
		},
		{
			name: "multiple expressions - true",
			whenExpressions: v1.StepWhenExpressions{
				{
					Input:    "foobar",
					Operator: selection.In,
					Values:   []string{"foobar"},
				}, {
					Input:    "foo",
					Operator: selection.NotIn,
					Values:   []string{"bar"},
				},
			},
			expected: true,
		},
		{
			name: "CEL is true",
			whenExpressions: v1.StepWhenExpressions{
				{
					CEL: "'foo'=='foo'",
				},
			},
			expected: true,
		},
		{
			name: "CEL is false",
			whenExpressions: v1.StepWhenExpressions{
				{
					CEL: "'foo'!='foo'",
				},
			},
			expected: false,
		},
		{
			name: "multiple expressions - 1. CEL is true 2. In Op is false, expect false",
			whenExpressions: v1.StepWhenExpressions{
				{
					CEL: "'foo'=='foo'",
				},
				{
					Input:    "foo",
					Operator: selection.In,
					Values:   []string{"bar"},
				},
			},
			expected: false,
		},
		{
			name: "multiple expressions - 1. CEL is true 2. CEL is false, expect false",
			whenExpressions: v1.StepWhenExpressions{
				{
					CEL: "'foo'=='foo'",
				},
				{
					CEL: "'xxx'!='xxx'",
				},
			},
			expected: false,
		},
		{
			name: "CEL is not evaluated to bool",
			whenExpressions: v1.StepWhenExpressions{
				{
					CEL: "'foo'",
				},
			},
			expected: false,
			wantErr:  true,
		},
		{
			name: "CEL cannot be compiled",
			whenExpressions: v1.StepWhenExpressions{
				{
					CEL: "foo==foo",
				},
			},
			expected: false,
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := Entrypointer{
				StepWhenExpressions: tc.whenExpressions,
			}
			allowExec, err := e.allowExec()
			if d := cmp.Diff(allowExec, tc.expected); d != "" {
				t.Errorf("expected equlity of execution evalution, but got: %t, want: %t", allowExec, tc.expected)
			}
			if (err != nil) != tc.wantErr {
				t.Errorf("error checking failed, err %v", err)
			}
		})
	}
}

func TestIsContextDeadlineError(t *testing.T) {
	ctxErr := ContextError(context.DeadlineExceeded.Error())
	if !IsContextDeadlineError(ctxErr) {
		t.Errorf("expected context deadline error, got %v", ctxErr)
	}
	normalErr := ContextError("normal error")
	if IsContextDeadlineError(normalErr) {
		t.Errorf("expected normal error, got %v", normalErr)
	}
}

func TestIsContextCanceledError(t *testing.T) {
	ctxErr := ContextError(context.Canceled.Error())
	if !IsContextCanceledError(ctxErr) {
		t.Errorf("expected context canceled error, got %v", ctxErr)
	}
	normalErr := ContextError("normal error")
	if IsContextCanceledError(normalErr) {
		t.Errorf("expected normal error, got %v", normalErr)
	}
}

func TestTerminationReason(t *testing.T) {
	tests := []struct {
		desc              string
		waitFiles         []string
		onError           string
		runError          error
		expectedRunErr    error
		expectedExitCode  *string
		expectedWrotefile *string
		expectedStatus    []result.RunResult
		when              v1.WhenExpressions
	}{
		{
			desc:              "reason completed",
			expectedExitCode:  ptr("0"),
			expectedWrotefile: ptr("postfile"),
			expectedStatus: []result.RunResult{
				{
					Key:        "StartedAt",
					ResultType: result.InternalTektonResultType,
				},
			},
		},
		{
			desc:              "reason continued",
			onError:           ContinueOnError,
			runError:          ptr(exec.ExitError{}),
			expectedRunErr:    ptr(exec.ExitError{}),
			expectedExitCode:  ptr("-1"),
			expectedWrotefile: ptr("postfile"),
			expectedStatus: []result.RunResult{
				{
					Key:        "ExitCode",
					Value:      "-1",
					ResultType: result.InternalTektonResultType,
				},
				{
					Key:        "StartedAt",
					ResultType: result.InternalTektonResultType,
				},
			},
		},
		{
			desc:              "reason errored",
			runError:          ptr(exec.Error{}),
			expectedRunErr:    ptr(exec.Error{}),
			expectedWrotefile: ptr("postfile.err"),
			expectedStatus: []result.RunResult{
				{
					Key:        "StartedAt",
					ResultType: result.InternalTektonResultType,
				},
			},
		},
		{
			desc:              "reason timedout",
			runError:          ErrContextDeadlineExceeded,
			expectedRunErr:    ErrContextDeadlineExceeded,
			expectedWrotefile: ptr("postfile.err"),
			expectedStatus: []result.RunResult{
				{
					Key:        "Reason",
					Value:      pod.TerminationReasonTimeoutExceeded,
					ResultType: result.InternalTektonResultType,
				},
				{
					Key:        "StartedAt",
					ResultType: result.InternalTektonResultType,
				},
			},
		},
		{
			desc:              "reason skipped due to previous step error",
			waitFiles:         []string{"file"},
			expectedRunErr:    ErrSkipPreviousStepFailed,
			expectedWrotefile: ptr("postfile.err"),
			expectedStatus: []result.RunResult{
				{
					Key:        "Reason",
					Value:      pod.TerminationReasonSkipped,
					ResultType: result.InternalTektonResultType,
				},
				{
					Key:        "StartedAt",
					ResultType: result.InternalTektonResultType,
				},
			},
		},
		{
			desc:              "reason skipped due to when expressions evaluation",
			expectedExitCode:  ptr("0"),
			expectedWrotefile: ptr("postfile"),
			when:              v1.StepWhenExpressions{{Input: "foo", Operator: selection.In, Values: []string{"bar"}}},
			expectedStatus: []result.RunResult{
				{
					Key:        "Reason",
					Value:      pod.TerminationReasonSkipped,
					ResultType: result.InternalTektonResultType,
				},
				{
					Key:        "StartedAt",
					ResultType: result.InternalTektonResultType,
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			fw, fr, fpw := &fakeWaiter{skipStep: true}, &fakeRunner{runError: test.runError}, &fakePostWriter{}

			tmpFolder := t.TempDir()

			terminationFile, err := os.CreateTemp(tmpFolder, "termination")
			if err != nil {
				t.Fatalf("unexpected error creating termination file: %v", err)
			}

			e := Entrypointer{
				Command:             append([]string{}, []string{}...),
				WaitFiles:           test.waitFiles,
				PostFile:            "postfile",
				Waiter:              fw,
				Runner:              fr,
				PostWriter:          fpw,
				TerminationPath:     terminationFile.Name(),
				BreakpointOnFailure: false,
				StepMetadataDir:     tmpFolder,
				OnError:             test.onError,
				StepWhenExpressions: test.when,
			}

			err = e.Go()

			if d := cmp.Diff(test.expectedRunErr, err); d != "" {
				t.Fatalf("entrypoint error doesn't match %s", diff.PrintWantGot(d))
			}

			if d := cmp.Diff(test.expectedExitCode, fpw.exitCode); d != "" {
				t.Fatalf("exitCode doesn't match %s", diff.PrintWantGot(d))
			}

			if d := cmp.Diff(test.expectedWrotefile, fpw.wrote); d != "" {
				t.Fatalf("wrote file doesn't match %s", diff.PrintWantGot(d))
			}

			termination, err := getTermination(t, terminationFile.Name())
			if err != nil {
				t.Fatalf("error getting termination output: %v", err)
			}

			if d := cmp.Diff(test.expectedStatus, termination); d != "" {
				t.Fatalf("termination status doesn't match %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestReadArtifactsFileDoesNotExist(t *testing.T) {
	t.Run("readArtifact file doesn't exist, empty result, no error.", func(t *testing.T) {
		dir := t.TempDir()
		fp := filepath.Join(dir, "provenance.json")
		got, err := readArtifacts(fp, result.StepArtifactsResultType)
		if err != nil {
			t.Fatalf("Did not expect and error but got: %v", err)
		}

		want := []result.RunResult{}
		if d := cmp.Diff(want, got); d != "" {
			t.Fatalf("artifacts don't match %s", diff.PrintWantGot(d))
		}
	})
}

func TestReadArtifactsFileExistNoError(t *testing.T) {
	t.Run("readArtifact file exist", func(t *testing.T) {
		dir := t.TempDir()
		fp := filepath.Join(dir, "provenance.json")
		err := os.WriteFile(fp, []byte{}, 0o755)
		if err != nil {
			t.Fatalf("Did not expect and error but got: %v", err)
		}
		got, err := readArtifacts(fp, result.StepArtifactsResultType)
		if err != nil {
			t.Fatalf("Did not expect and error but got: %v", err)
		}

		want := []result.RunResult{{Key: fp, Value: "", ResultType: 5}}
		if d := cmp.Diff(want, got); d != "" {
			t.Fatalf("artifacts don't match %s", diff.PrintWantGot(d))
		}
	})
}

func TestReadArtifactsFileExistReadError(t *testing.T) {
	t.Run("readArtifact file exist", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skipf("Test doesn't work when running with root")
		}
		dir := t.TempDir()
		fp := filepath.Join(dir, "provenance.json")
		err := os.WriteFile(fp, []byte{}, 0o000)
		if err != nil {
			t.Fatalf("Did not expect and error but got: %v", err)
		}
		got, err := readArtifacts(fp, result.StepArtifactsResultType)

		if err == nil {
			t.Fatalf("expecting error but got nil")
		}

		var want []result.RunResult
		if d := cmp.Diff(want, got); d != "" {
			t.Fatalf("artifacts don't match %s", diff.PrintWantGot(d))
		}
	})
}

func TestGetStepArtifactsPath(t *testing.T) {
	t.Run("test get step artifacts path", func(t *testing.T) {
		got := getStepArtifactsPath("a", "b")
		want := "a/b/artifacts/provenance.json"
		if d := cmp.Diff(want, got); d != "" {
			t.Fatalf("path doesn't match %s", diff.PrintWantGot(d))
		}
	})
}

func TestLoadStepArtifacts(t *testing.T) {
	tests := []struct {
		desc        string
		wantErr     bool
		want        v1.Artifacts
		fileContent string
		mode        os.FileMode
	}{
		{
			desc:        "read artifact success",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]}]}`,
			want: v1.Artifacts{
				Inputs: []v1.Artifact{{Name: "inputs", Values: []v1.ArtifactValue{{
					Digest: map[v1.Algorithm]string{"sha256": "cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},
					Uri:    "pkg:example.github.com/inputs",
				}}}},
				Outputs: []v1.Artifact{{Name: "image", Values: []v1.ArtifactValue{{
					Digest: map[v1.Algorithm]string{"sha256": "64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},
					Uri:    "docker:example.registry.com/outputs",
				}}}},
			},
			mode: 0o755,
		},
		{
			desc:    "read artifact file doesn't exist, error",
			want:    v1.Artifacts{},
			wantErr: true,
		},
		{
			desc:        "read artifact, mal-formatted json, error",
			fileContent: `{\\`,
			mode:        0o755,
			wantErr:     true,
		},
		{
			desc:        "read artifact, file cannot be read, error",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]}]}`,
			mode:        0o000,
			wantErr:     true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			if tc.mode == 0o000 && os.Getuid() == 0 {
				t.Skipf("Test doesn't work when running with root")
			}
			dir := t.TempDir()
			name := "step-name"
			artifactsPath := getStepArtifactsPath(dir, name)
			if tc.fileContent != "" {
				err := os.MkdirAll(filepath.Dir(artifactsPath), 0o755)
				if err != nil {
					t.Fatalf("fail to create dir %v", err)
				}
				err = os.WriteFile(artifactsPath, []byte(tc.fileContent), tc.mode)
				if err != nil {
					return
				}
			}
			got, err := loadStepArtifacts(dir, name)

			if tc.wantErr != (err != nil) {
				t.Fatalf("Error checking failed %v", err)
			}
			if d := cmp.Diff(tc.want, got); d != "" {
				t.Fatalf("artifacts don't match %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestParseArtifactTemplate(t *testing.T) {
	tests := []struct {
		desc    string
		input   string
		want    ArtifactTemplate
		wantErr bool
	}{
		{
			desc:  "valid outputs template",
			input: "$(steps.name.outputs.aaa)",
			want: ArtifactTemplate{
				ContainerName: "step-name",
				Type:          "outputs",
				ArtifactName:  "aaa",
			},
		},
		{
			desc:  "valid inputs template",
			input: "$(steps.name.inputs.aaa)",
			want: ArtifactTemplate{
				ContainerName: "step-name",
				Type:          "inputs",
				ArtifactName:  "aaa",
			},
		},
		{
			desc:    "invalid template with artifact name, no prefix and suffix",
			input:   "steps.name.outputs.aaa",
			wantErr: true,
		},
		{
			desc:    "invalid template with 5 segments",
			input:   "$(steps.name.outputs.aaa.sss)",
			wantErr: true,
		},
		{
			desc:    "invalid template with 2 segments",
			input:   "$(steps.name)",
			wantErr: true,
		},
		{
			desc:    "invalid template concatenated with valid template",
			input:   "aaa$(steps.name.outputs.aaa)",
			wantErr: true,
		},
		{
			desc:    "invalid template segment 3 is not correct",
			input:   "$(steps.name.xxxx.aaa)",
			wantErr: true,
		},
		{
			desc:    "invalid template -- two valid template concatenation",
			input:   "$(steps.name.outputs.aaa)$(steps.name.outputs.aaa)",
			wantErr: true,
		},
		{
			desc:    "invalid template -- empty",
			input:   "",
			wantErr: true,
		},
		{
			desc:    "invalid template -- extra )",
			input:   "$(steps.name.outputs.aaa))",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			got, err := parseArtifactTemplate(tc.input)
			if tc.wantErr != (err != nil) {
				t.Fatalf("Error checking failed %v", err)
			}
			if d := cmp.Diff(tc.want, got); d != "" {
				t.Fatalf("ArtifactTemplate doesn't match %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestGetArtifactValues(t *testing.T) {
	name := "name"

	tests := []struct {
		desc        string
		wantErr     bool
		want        string
		fileContent string
		mode        os.FileMode
		template    string
	}{
		{
			desc:        "read outputs artifact with artifact name, success",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]}]}`,
			want:        `[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]`,
			mode:        0o755,
			template:    fmt.Sprintf("$(steps.%s.outputs.image)", name),
		},
		{
			desc:        "read inputs artifact with artifact name, success",
			fileContent: `{"outputs":[{"name":"outputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/outputs"}]}],"inputs":[{"name":"input","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/inputs"}]}]}`,
			want:        `[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/inputs"}]`,
			mode:        0o755,
			template:    fmt.Sprintf("$(steps.%s.inputs.input)", name),
		},
		{
			desc:        "read outputs artifact with artifact name, multiple outputs, success",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]},{"name":"output2","values":[{"digest":{"sha256":"22222157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f13402222"},"uri":"docker2:example.registry.com/outputs"}]}]}`,
			want:        `[{"digest":{"sha256":"22222157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f13402222"},"uri":"docker2:example.registry.com/outputs"}]`,
			mode:        0o755,
			template:    fmt.Sprintf("$(steps.%s.outputs.output2)", name),
		},
		{
			desc:        "read inputs artifact with artifact name, multiple inputs, success",
			fileContent: `{"outputs":[{"name":"outputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/outputs"}]}],"inputs":[{"name":"input","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/inputs"}]},{"name":"input2","values":[{"digest":{"sha256":"22222157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f13402222"},"uri":"docker2:example.registry.com/inputs"}]}]}`,
			want:        `[{"digest":{"sha256":"22222157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f13402222"},"uri":"docker2:example.registry.com/inputs"}]`,
			mode:        0o755,
			template:    fmt.Sprintf("$(steps.%s.inputs.input2)", name),
		},
		{
			desc:        "invalid template",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]},{"name":"output2","values":[{"digest":{"sha256":"22222157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f13402222"},"uri":"docker2:example.registry.com/outputs"}]}]}`,
			mode:        0o755,
			template:    fmt.Sprintf("$(steps.%s.outputs.output2.333)", name),
			wantErr:     true,
		},
		{
			desc:        "fail to load artifacts",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]},{"name":"output2","values":[{"digest":{"sha256":"22222157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f13402222"},"uri":"docker2:example.registry.com/outputs"}]}]}`,
			mode:        0o000,
			template:    fmt.Sprintf("$(steps.%s.outputs.output2.333)", name),
			wantErr:     true,
		},
		{
			desc:        "template not found",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]},{"name":"output2","values":[{"digest":{"sha256":"22222157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f13402222"},"uri":"docker2:example.registry.com/outputs"}]}]}`,
			mode:        0o755,
			template:    fmt.Sprintf("$(steps.%s.outputs.output3)", name),
			wantErr:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			if tc.mode == 0o000 && os.Getuid() == 0 {
				t.Skipf("Test doesn't work when running with root")
			}
			dir := t.TempDir()
			artifactsPath := getStepArtifactsPath(dir, "step-"+name)
			if tc.fileContent != "" {
				err := os.MkdirAll(filepath.Dir(artifactsPath), 0o755)
				if err != nil {
					t.Fatalf("fail to create dir %v", err)
				}
				err = os.WriteFile(artifactsPath, []byte(tc.fileContent), tc.mode)
				if err != nil {
					t.Fatalf("fail to write to file %v", err)
				}
			}

			got, err := getArtifactValues(dir, tc.template)
			if tc.wantErr != (err != nil) {
				t.Fatalf("Error checking failed %v", err)
			}

			if d := cmp.Diff(tc.want, got); d != "" {
				t.Fatalf("artifactValues don't match %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestApplyStepArtifactSubstitutionsCommandSuccess(t *testing.T) {
	stepName := "name"
	scriptDir := t.TempDir()
	cur := ScriptDir
	ScriptDir = scriptDir
	t.Cleanup(func() {
		ScriptDir = cur
	})

	tests := []struct {
		desc          string
		wantErr       bool
		want          string
		fileContent   string
		mode          os.FileMode
		scriptContent string
		scriptFile    string
		command       []string
	}{
		{
			desc:          "apply substitution to command from script file, success",
			fileContent:   `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]}]}`,
			want:          `echo [{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]`,
			mode:          0o755,
			scriptContent: fmt.Sprintf("echo $(steps.%s.outputs.image)", stepName),
			scriptFile:    filepath.Join(scriptDir, "foo.sh"),
			command:       []string{filepath.Join(scriptDir, "foo.sh")},
		},
	}
	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			stepDir := t.TempDir()
			artifactsPath := getStepArtifactsPath(stepDir, "step-"+stepName)
			if tc.fileContent != "" {
				err := os.MkdirAll(filepath.Dir(artifactsPath), 0o755)
				if err != nil {
					t.Fatalf("fail to create stepDir %v", err)
				}
				err = os.WriteFile(artifactsPath, []byte(tc.fileContent), tc.mode)
				if err != nil {
					t.Fatalf("fail to write to file %v", err)
				}
			}
			if tc.scriptContent != "" {
				err := os.WriteFile(tc.scriptFile, []byte(tc.scriptContent), 0o755)
				if err != nil {
					t.Fatalf("failed to write script to scriptFile %v", err)
				}
			}
			e := Entrypointer{Command: tc.command}
			err := e.applyStepArtifactSubstitutions(stepDir)
			if tc.wantErr != (err != nil) {
				t.Fatalf("Error checking failed %v", err)
			}
			got, err := os.ReadFile(e.Command[0])
			if err != nil {
				t.Fatalf("faile to read replaced script file %v", err)
			}

			if d := cmp.Diff(tc.want, string(got)); d != "" {
				t.Fatalf("command doesn't match %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestApplyStepArtifactSubstitutionsCommand(t *testing.T) {
	stepName := "name"
	scriptDir := t.TempDir()
	cur := ScriptDir
	ScriptDir = scriptDir
	t.Cleanup(func() {
		ScriptDir = cur
	})

	tests := []struct {
		desc          string
		wantErr       bool
		want          []string
		fileContent   string
		mode          os.FileMode
		scriptContent string
		scriptFile    string
		command       []string
	}{
		{
			desc:          "apply substitution script, fail to read artifacts",
			fileContent:   `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]}]}`,
			want:          []string{filepath.Join(scriptDir, "foo2.sh")},
			mode:          0o000,
			wantErr:       true,
			scriptContent: fmt.Sprintf("echo $(steps.%s.outputs.image)", stepName),
			scriptFile:    filepath.Join(scriptDir, "foo2.sh"),
			command:       []string{filepath.Join(scriptDir, "foo2.sh")},
		},
		{
			desc:          "apply substitution to command from script file , no matches success",
			fileContent:   `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]}]}`,
			want:          []string{filepath.Join(scriptDir, "bar.sh")},
			mode:          0o755,
			scriptContent: "echo 123",
			scriptFile:    filepath.Join(scriptDir, "bar.sh"),
			command:       []string{filepath.Join(scriptDir, "bar.sh")},
		},
		{
			desc:        "apply substitution to inline command, success",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]}]}`,
			want:        []string{"echo", `[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]`, "|", "jq", "."},
			mode:        0o755,
			command:     []string{"echo", fmt.Sprintf("$(steps.%s.outputs.image)", stepName), "|", "jq", "."},
		},
		{
			desc:        "apply substitution to inline command, fail to read, command no change",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]}]}`,
			want:        []string{"echo", fmt.Sprintf("$(steps.%s.outputs.image)", stepName), "|", "jq", "."},
			mode:        0o000,
			wantErr:     true,
			command:     []string{"echo", fmt.Sprintf("$(steps.%s.outputs.image)", stepName), "|", "jq", "."},
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			if tc.mode == 0o000 && os.Getuid() == 0 {
				t.Skipf("Test doesn't work when running with root")
			}
			stepDir := t.TempDir()
			artifactsPath := getStepArtifactsPath(stepDir, "step-"+stepName)
			if tc.fileContent != "" {
				err := os.MkdirAll(filepath.Dir(artifactsPath), 0o755)
				if err != nil {
					t.Fatalf("fail to create stepDir %v", err)
				}
				err = os.WriteFile(artifactsPath, []byte(tc.fileContent), tc.mode)
				if err != nil {
					t.Fatalf("fail to write to file %v", err)
				}
			}
			if tc.scriptContent != "" {
				err := os.WriteFile(tc.scriptFile, []byte(tc.scriptContent), 0o755)
				if err != nil {
					t.Fatalf("failed to write script to scriptFile %v", err)
				}
			}
			e := Entrypointer{Command: tc.command}
			err := e.applyStepArtifactSubstitutions(stepDir)
			if tc.wantErr != (err != nil) {
				t.Fatalf("Error checking failed %v", err)
			}
			got := e.Command

			if d := cmp.Diff(tc.want, got); d != "" {
				t.Fatalf("command doesn't match %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestApplyStepArtifactSubstitutionsEnv(t *testing.T) {
	stepName := "name"
	scriptDir := t.TempDir()
	cur := ScriptDir
	ScriptDir = scriptDir
	t.Cleanup(func() {
		ScriptDir = cur
	})
	tests := []struct {
		desc        string
		wantErr     bool
		want        string
		fileContent string
		mode        os.FileMode
		envKey      string
		envValue    string
	}{
		{
			desc:        "apply substitution to env, no matches, no changes",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]}]}`,
			mode:        0o755,
			envKey:      "aaa",
			envValue:    "bbb",
			want:        "bbb",
		},
		{
			desc:        "apply substitution to env, matches found, has change",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]}]}`,
			mode:        0o755,
			envKey:      "aaa",
			envValue:    fmt.Sprintf("abc-$(steps.%s.outputs.image)", stepName),
			want:        `abc-[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]`,
		},
		{
			desc:        "apply substitution to env, matches found, read artifacts failed.",
			fileContent: `{"inputs":[{"name":"inputs","values":[{"digest":{"sha256":"cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"},"uri":"pkg:example.github.com/inputs"}]}],"outputs":[{"name":"image","values":[{"digest":{"sha256":"64d0b157fdf2d7f6548836dd82085fd8401c9481a9f59e554f1b337f134074b0"},"uri":"docker:example.registry.com/outputs"}]}]}`,
			mode:        0o000,
			envKey:      "aaa",
			envValue:    fmt.Sprintf("abc-$(steps.%s.outputs.image)", stepName),
			want:        fmt.Sprintf("abc-$(steps.%s.outputs.image)", stepName),
			wantErr:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			if tc.mode == 0o000 && os.Getuid() == 0 {
				t.Skipf("Test doesn't work when running with root")
			}
			stepDir := t.TempDir()
			artifactsPath := getStepArtifactsPath(stepDir, "step-"+stepName)
			if tc.fileContent != "" {
				err := os.MkdirAll(filepath.Dir(artifactsPath), 0o755)
				if err != nil {
					t.Fatalf("fail to create stepDir %v", err)
				}
				err = os.WriteFile(artifactsPath, []byte(tc.fileContent), tc.mode)
				if err != nil {
					t.Fatalf("fail to write to file %v", err)
				}
			}
			e := Entrypointer{}
			t.Setenv(tc.envKey, tc.envValue)
			err := e.applyStepArtifactSubstitutions(stepDir)

			if tc.wantErr != (err != nil) {
				t.Fatalf("Error checking failed %v", err)
			}
			got := os.Getenv(tc.envKey)

			if d := cmp.Diff(tc.want, got); d != "" {
				t.Fatalf("env doesn't match %s", diff.PrintWantGot(d))
			}
		})
	}
}

func getTermination(t *testing.T, terminationFile string) ([]result.RunResult, error) {
	t.Helper()
	fileContents, err := os.ReadFile(terminationFile)
	if err != nil {
		return nil, err
	}

	logger, _ := logging.NewLogger("", "status")
	terminationStatus, err := termination.ParseMessage(logger, string(fileContents))
	if err != nil {
		return nil, err
	}

	for i, termination := range terminationStatus {
		if termination.Key == "StartedAt" {
			terminationStatus[i].Value = ""
		}
	}
	return terminationStatus, nil
}

type fakeWaiter struct {
	sync.Mutex
	waited             []string
	waitCancelDuration time.Duration
	skipStep           bool
}

func (f *fakeWaiter) Wait(ctx context.Context, file string, _ bool, _ bool) error {
	switch {
	case file == pod.DownwardMountCancelFile && f.waitCancelDuration > 0:
		time.Sleep(f.waitCancelDuration)
	case file == pod.DownwardMountCancelFile:
		return nil
	case f.skipStep:
		return ErrSkipPreviousStepFailed
	}

	f.Lock()
	f.waited = append(f.waited, file)
	f.Unlock()
	return nil
}

type fakeRunner struct {
	args     *[]string
	runError error
}

func (f *fakeRunner) Run(ctx context.Context, args ...string) error {
	f.args = &args
	return f.runError
}

type fakePostWriter struct {
	wrote        *string
	exitCodeFile *string
	exitCode     *string
}

func (f *fakePostWriter) Write(file, content string) {
	if content == "" {
		f.wrote = &file
	} else {
		f.exitCodeFile = &file
		f.exitCode = &content
	}
}

type fakeErrorWaiter struct{ waited *string }

func (f *fakeErrorWaiter) Wait(ctx context.Context, file string, expectContent bool, breakpointOnFailure bool) error {
	f.waited = &file
	return errors.New("waiter failed")
}

type fakeErrorRunner struct{ args *[]string }

func (f *fakeErrorRunner) Run(ctx context.Context, args ...string) error {
	f.args = &args
	return errors.New("runner failed")
}

type fakeZeroTimeoutRunner struct{ args *[]string }

func (f *fakeZeroTimeoutRunner) Run(ctx context.Context, args ...string) error {
	f.args = &args
	if _, ok := ctx.Deadline(); ok == true {
		return errors.New("context deadline should not be set with a zero timeout duration")
	}
	return errors.New("runner failed")
}

type fakeTimeoutRunner struct{ args *[]string }

func (f *fakeTimeoutRunner) Run(ctx context.Context, args ...string) error {
	f.args = &args
	if _, ok := ctx.Deadline(); ok == false {
		return errors.New("context deadline should have been set because of a timeout")
	}
	return errors.New("runner failed")
}

type fakeExitErrorRunner struct{ args *[]string }

func (f *fakeExitErrorRunner) Run(ctx context.Context, args ...string) error {
	f.args = &args
	return exec.Command("ls", "/bogus/path").Run()
}

type fakeLongRunner struct {
	runningDuration time.Duration
	waitingDuration time.Duration
}

func (f *fakeLongRunner) Run(ctx context.Context, _ ...string) error {
	if f.waitingDuration < f.runningDuration {
		return ErrContextDeadlineExceeded
	}
	select {
	case <-time.After(f.runningDuration):
		return nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return ErrContextCanceled
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ErrContextDeadlineExceeded
		}
		return nil
	}
}

type fakeResultsWriter struct {
	args           *[]string
	resultsToWrite map[string]string
}

func (f *fakeResultsWriter) Run(ctx context.Context, args ...string) error {
	f.args = &args
	for k, v := range f.resultsToWrite {
		err := os.WriteFile(k, []byte(v), 0o666)
		if err != nil {
			return err
		}
	}
	return nil
}

func getMockSpireClient(ctx context.Context) (spire.EntrypointerAPIClient, spire.ControllerAPIClient, *v1beta1.TaskRun) {
	tr := &v1beta1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "taskrun-example",
			Namespace: "foo",
		},
		Spec: v1beta1.TaskRunSpec{
			TaskRef: &v1beta1.TaskRef{
				Name:       "taskname",
				APIVersion: "a1",
			},
			ServiceAccountName: "test-sa",
		},
	}

	sc := &spire.MockClient{}

	_ = sc.CreateEntries(ctx, tr, nil, 10000)

	// bootstrap with about 20 calls to sign which should be enough for testing
	id := sc.GetIdentity(tr)
	for range 20 {
		sc.SignIdentities = append(sc.SignIdentities, id)
	}

	return sc, sc, tr
}

func ptr[T any](value T) *T {
	return &value
}

func TestWriteTerminationMessage_Compression(t *testing.T) {
	results := []result.RunResult{
		{Key: "foo", Value: "bar", ResultType: result.TaskRunResultType},
		{Key: "baz", Value: "qux", ResultType: result.TaskRunResultType},
	}

	for _, tc := range []struct {
		desc     string
		compress bool
	}{
		{desc: "plain JSON", compress: false},
		{desc: "compressed", compress: true},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			tmpFile := filepath.Join(t.TempDir(), "termination")
			e := Entrypointer{
				CompressTerminationMessage: tc.compress,
			}
			if err := e.writeTerminationMessage(tmpFile, results); err != nil {
				t.Fatalf("writeTerminationMessage: %v", err)
			}

			fileContents, err := os.ReadFile(tmpFile)
			if err != nil {
				t.Fatalf("reading termination file: %v", err)
			}

			hasPrefix := strings.HasPrefix(string(fileContents), "tknz:")
			if tc.compress {
				// Compressed output may fall back to plain JSON if compression
				// doesn't save space for small payloads, so we accept either.
				// What matters is that the round-trip through parse works.
				logger, _ := logging.NewLogger("", "status")
				parsed, err := termination.ParseMessage(logger, string(fileContents))
				if err != nil {
					t.Fatalf("ParseMessage failed: %v", err)
				}
				if len(parsed) != len(results) {
					t.Errorf("expected %d results, got %d", len(results), len(parsed))
				}
			} else {
				if hasPrefix {
					t.Errorf("expected plain JSON, got compressed output with tknz: prefix")
				}
				var parsed []result.RunResult
				if err := json.Unmarshal(fileContents, &parsed); err != nil {
					t.Fatalf("plain JSON unmarshal failed: %v", err)
				}
				if len(parsed) != len(results) {
					t.Errorf("expected %d results, got %d", len(results), len(parsed))
				}
			}
		})
	}
}

func TestEntrypointer_DeclaredOutputNeverProduced(t *testing.T) {
	tmpDir := t.TempDir()
	stepDir := filepath.Join(tmpDir, "step-meta")
	if err := os.MkdirAll(filepath.Join(stepDir, "results"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stepDir, "artifacts"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	terminationFile, err := os.CreateTemp(tmpDir, "termination")
	if err != nil {
		t.Fatal(err)
	}
	terminationPath := terminationFile.Name()
	terminationFile.Close()

	outputDir := filepath.Join(tmpDir, "artifact-output")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatal(err)
	}

	timeout := time.Duration(0)
	err = Entrypointer{
		Command:         []string{"echo", "done"},
		Waiter:          &fakeWaiter{},
		Runner:          &fakeRunner{},
		PostWriter:      &fakePostWriter{},
		TerminationPath: terminationPath,
		StepMetadataDir: stepDir,
		Timeout:         &timeout,
		ArtifactOutputs: []ArtifactOutput{
			{
				Name: "missing-output",
				Type: "content",
				Path: outputDir,
			},
		},
	}.Go()
	if err != nil {
		t.Fatalf("expected step to succeed (output skipped, not errored) but got: %v", err)
	}
}

func TestEntrypointer_ReferenceOutputSkippedWhenFileAbsent(t *testing.T) {
	tmpDir := t.TempDir()
	stepDir := filepath.Join(tmpDir, "step-meta")
	if err := os.MkdirAll(filepath.Join(stepDir, "results"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stepDir, "artifacts"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	terminationFile, err := os.CreateTemp(tmpDir, "termination")
	if err != nil {
		t.Fatal(err)
	}
	terminationPath := terminationFile.Name()
	terminationFile.Close()

	// The .uri file does NOT exist — simulates a preparation step running
	// before the step that actually produces the reference artifact.
	uriFile := filepath.Join(tmpDir, "outputs", "image.uri")
	if err := os.MkdirAll(filepath.Dir(uriFile), 0o755); err != nil {
		t.Fatal(err)
	}

	timeout := time.Duration(0)
	err = Entrypointer{
		Command:         []string{"echo", "done"},
		Waiter:          &fakeWaiter{},
		Runner:          &fakeRunner{},
		PostWriter:      &fakePostWriter{},
		TerminationPath: terminationPath,
		StepMetadataDir: stepDir,
		Timeout:         &timeout,
		ArtifactOutputs: []ArtifactOutput{
			{
				Name: "image",
				Type: "reference",
				Path: uriFile,
			},
		},
	}.Go()
	if err != nil {
		t.Fatalf("expected step to succeed (reference output skipped when .uri file absent), got: %v", err)
	}
}

func TestEntrypointer_ContentOutputOverwriteDetected(t *testing.T) {
	tmpDir := t.TempDir()
	stepDir := filepath.Join(tmpDir, "step-meta")
	if err := os.MkdirAll(filepath.Join(stepDir, "results"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stepDir, "artifacts"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	terminationFile, err := os.CreateTemp(tmpDir, "termination")
	if err != nil {
		t.Fatal(err)
	}
	terminationPath := terminationFile.Name()
	terminationFile.Close()

	outputDir := filepath.Join(tmpDir, "artifact-output")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Pre-existing file from a previous step — the current step will
	// overwrite it without changing the file count.
	existingFile := filepath.Join(outputDir, "data.txt")
	if err := os.WriteFile(existingFile, []byte("old-content"), 0o600); err != nil {
		t.Fatal(err)
	}

	timeout := time.Duration(0)
	runner := &fakeCallbackRunner{fn: func() {
		time.Sleep(10 * time.Millisecond)
		if err := os.WriteFile(existingFile, []byte("new-content-from-step"), 0o600); err != nil {
			t.Fatal(err)
		}
	}}

	err = Entrypointer{
		Command:         []string{"echo", "done"},
		Waiter:          &fakeWaiter{},
		Runner:          runner,
		PostWriter:      &fakePostWriter{},
		TerminationPath: terminationPath,
		StepMetadataDir: stepDir,
		Timeout:         &timeout,
		ArtifactOutputs: []ArtifactOutput{
			{
				Name: "data",
				Type: "content",
				Path: outputDir,
			},
		},
	}.Go()
	if err != nil {
		t.Fatalf("expected step to succeed (overwritten artifact should be detected and uploaded), got: %v", err)
	}

	// Verify that the artifact was recorded in the termination message.
	termBytes, readErr := os.ReadFile(terminationPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(termBytes), "artifact-data") {
		t.Errorf("expected termination message to contain artifact-data record for the overwritten artifact, got: %s", string(termBytes))
	}
}

type fakeCallbackRunner struct {
	fn func()
}

func (f *fakeCallbackRunner) Run(ctx context.Context, args ...string) error {
	if f.fn != nil {
		f.fn()
	}
	return nil
}

func TestEntrypointer_UnreadableOutputFileFailsStep(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("test requires non-root to enforce permission errors")
	}
	tmpDir := t.TempDir()
	stepDir := filepath.Join(tmpDir, "step-meta")
	if err := os.MkdirAll(filepath.Join(stepDir, "results"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stepDir, "artifacts"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	terminationFile, err := os.CreateTemp(tmpDir, "termination")
	if err != nil {
		t.Fatal(err)
	}
	terminationPath := terminationFile.Name()
	terminationFile.Close()

	outputDir := filepath.Join(tmpDir, "artifact-output")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatal(err)
	}

	runner := &fakeCallbackRunner{fn: func() {
		if err := os.WriteFile(filepath.Join(outputDir, "secret.dat"), []byte("hidden"), 0o000); err != nil {
			t.Fatal(err)
		}
	}}

	postFile := filepath.Join(tmpDir, "post-file")
	fpw := &fakePostWriter{}
	timeout := time.Duration(0)
	err = Entrypointer{
		Command:         []string{"echo", "done"},
		Waiter:          &fakeWaiter{},
		Runner:          runner,
		PostWriter:      fpw,
		PostFile:        postFile,
		TerminationPath: terminationPath,
		StepMetadataDir: stepDir,
		Timeout:         &timeout,
		ArtifactOutputs: []ArtifactOutput{
			{
				Name: "data",
				Type: "content",
				Path: outputDir,
			},
		},
	}.Go()
	if err == nil {
		t.Fatal("expected step to fail when output directory contains unreadable files, but it succeeded")
	}
	if !strings.Contains(err.Error(), "unreadable files") {
		t.Errorf("expected error about unreadable files, got: %v", err)
	}
	if fpw.wrote == nil || *fpw.wrote != postFile+".err" {
		t.Errorf("expected PostFile %s.err to be written on failure, got: %v", postFile, fpw.wrote)
	}
}

func TestEntrypointer_UnreadablePreExistingOutputFailsStep(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("test requires non-root to enforce permission errors")
	}
	tmpDir := t.TempDir()
	stepDir := filepath.Join(tmpDir, "step-meta")
	if err := os.MkdirAll(filepath.Join(stepDir, "results"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stepDir, "artifacts"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	terminationFile, err := os.CreateTemp(tmpDir, "termination")
	if err != nil {
		t.Fatal(err)
	}
	terminationPath := terminationFile.Name()
	terminationFile.Close()

	outputDir := filepath.Join(tmpDir, "artifact-output")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outputDir, "leftover.dat"), []byte("stale"), 0o000); err != nil {
		t.Fatal(err)
	}

	postFile := filepath.Join(tmpDir, "post-file")
	fpw := &fakePostWriter{}
	fr := &fakeRunner{}
	timeout := time.Duration(0)
	err = Entrypointer{
		Command:         []string{"echo", "done"},
		Waiter:          &fakeWaiter{},
		Runner:          fr,
		PostWriter:      fpw,
		PostFile:        postFile,
		TerminationPath: terminationPath,
		StepMetadataDir: stepDir,
		Timeout:         &timeout,
		ArtifactOutputs: []ArtifactOutput{
			{
				Name: "data",
				Type: "content",
				Path: outputDir,
			},
		},
	}.Go()
	if err == nil {
		t.Fatal("expected step to fail when output directory already contains unreadable files before step execution")
	}
	if !strings.Contains(err.Error(), "unreadable files before step execution") {
		t.Errorf("expected error about unreadable files before step, got: %v", err)
	}
	if fr.args != nil {
		t.Error("expected the step command to NOT be executed when pre-step fingerprint fails")
	}
	if fpw.wrote == nil || *fpw.wrote != postFile+".err" {
		t.Errorf("expected PostFile %s.err to be written on failure, got: %v", postFile, fpw.wrote)
	}
}

func TestWouldOverflowTerminationMessage(t *testing.T) {
	smallEntry := result.RunResult{
		Key:        "artifact-small",
		Value:      `{"digest":{"sha256":"abc"},"size":10}`,
		ResultType: result.StepArtifactsResultType,
	}
	largeValue := strings.Repeat("x", 3000)
	largeEntry := result.RunResult{
		Key:        "artifact-large",
		Value:      largeValue,
		ResultType: result.StepArtifactsResultType,
	}

	tests := []struct {
		name               string
		output             []result.RunResult
		newEntry           result.RunResult
		pendingResultsSize int
		wantOverflow       bool
	}{
		{
			name:               "small entry with no pending results fits",
			output:             []result.RunResult{},
			newEntry:           smallEntry,
			pendingResultsSize: 0,
			wantOverflow:       false,
		},
		{
			name:               "small entry with large pending results overflows",
			output:             []result.RunResult{},
			newEntry:           smallEntry,
			pendingResultsSize: 4096,
			wantOverflow:       true,
		},
		{
			name:               "large existing output plus new entry overflows",
			output:             []result.RunResult{largeEntry},
			newEntry:           largeEntry,
			pendingResultsSize: 0,
			wantOverflow:       true,
		},
		{
			name:               "small entry with moderate pending results fits",
			output:             []result.RunResult{},
			newEntry:           smallEntry,
			pendingResultsSize: 2000,
			wantOverflow:       false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := wouldOverflowTerminationMessage(tt.output, tt.newEntry, tt.pendingResultsSize)
			if got != tt.wantOverflow {
				t.Errorf("wouldOverflowTerminationMessage() = %v, want %v", got, tt.wantOverflow)
			}
		})
	}
}

func TestEstimatePendingResultsBytes(t *testing.T) {
	tmpDir := t.TempDir()
	// When ResultsDirectory is set, both task and step results read from it.
	resultDir := filepath.Join(tmpDir, "results")
	if err := os.MkdirAll(resultDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(resultDir, "task-result"), []byte("task-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resultDir, "step-result"), []byte("step-value"), 0o600); err != nil {
		t.Fatal(err)
	}

	e := Entrypointer{
		Results:          []string{"task-result", "missing-result"},
		StepResults:      []string{"step-result"},
		ResultsDirectory: resultDir,
		StepMetadataDir:  tmpDir,
	}

	got, err := e.estimatePendingResultsBytes()
	if err != nil {
		t.Fatal(err)
	}
	if got <= 0 {
		t.Fatalf("estimatePendingResultsBytes() = %d, want > 0", got)
	}

	taskEntry := result.RunResult{Key: "task-result", Value: "task-value", ResultType: result.TaskRunResultType}
	stepEntry := result.RunResult{Key: "step-result", Value: "step-value", ResultType: result.StepResultType}
	taskJSON, err := json.Marshal(taskEntry)
	if err != nil {
		t.Fatal(err)
	}
	stepJSON, err := json.Marshal(stepEntry)
	if err != nil {
		t.Fatal(err)
	}
	expected := len(taskJSON) + 1 + len(stepJSON) + 1

	if got != expected {
		t.Errorf("estimatePendingResultsBytes() = %d, want %d", got, expected)
	}
}

func TestEstimatePendingResultsBytes_Provenance(t *testing.T) {
	dir := t.TempDir()
	stepDir := filepath.Join(dir, "step")
	artifactsDir := filepath.Join(dir, "artifacts")
	stepPath := filepath.Join(stepDir, "artifacts", "provenance.json")
	taskPath := filepath.Join(artifactsDir, "provenance.json")
	entries := []result.RunResult{
		{Key: stepPath, Value: `{"outputs":[{"name":"step","values":[{"uri":"https://example.com/?a=1&b=2"}]}]}`, ResultType: result.StepArtifactsResultType},
		{Key: taskPath, Value: "{\n\"outputs\":[]\n}", ResultType: result.TaskRunArtifactsResultType},
	}
	expected := 0
	for _, entry := range entries {
		if err := os.MkdirAll(filepath.Dir(entry.Key), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(entry.Key, []byte(entry.Value), 0o600); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		expected += len(data) + 1
	}
	e := Entrypointer{
		StepMetadataDir:        stepDir,
		ArtifactsDirectory:     artifactsDir,
		ResultExtractionMethod: ResultExtractionMethodTerminationMessage,
	}
	got, err := e.estimatePendingResultsBytes()
	if err != nil {
		t.Fatal(err)
	}
	if got != expected {
		t.Errorf("provenance size = %d, want serialized size %d", got, expected)
	}

	e.ResultExtractionMethod = "sidecar-logs"
	got, err = e.estimatePendingResultsBytes()
	if err != nil {
		t.Fatal(err)
	}
	if got != 0 {
		t.Errorf("provenance size with sidecar extraction = %d, want 0", got)
	}

	e.ResultExtractionMethod = ResultExtractionMethodTerminationMessage
	for _, entry := range entries {
		if err := os.Remove(entry.Key); err != nil {
			t.Fatal(err)
		}
	}
	got, err = e.estimatePendingResultsBytes()
	if err != nil || got != 0 {
		t.Fatalf("missing provenance: size = %d, error = %v; want 0, nil", got, err)
	}
	for _, path := range []string{stepPath, taskPath} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := e.estimatePendingResultsBytes(); err == nil {
			t.Errorf("expected read error for provenance directory %s", path)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDirFingerprintUnambiguousFileBoundaries(t *testing.T) {
	oneFile := t.TempDir()
	twoFiles := t.TempDir()
	for _, file := range []struct {
		dir, name, content string
	}{
		{oneFile, "a", "x\x00b\x00y"},
		{twoFiles, "a", "x"},
		{twoFiles, "b", "y"},
	} {
		if err := os.WriteFile(filepath.Join(file.dir, file.name), []byte(file.content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	first, err := dirFingerprint(oneFile)
	if err != nil {
		t.Fatal(err)
	}
	second, err := dirFingerprint(twoFiles)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("different directory layouts must have different fingerprints")
	}
}

func TestDirFingerprint(t *testing.T) {
	dir := t.TempDir()

	fpEmpty, err := dirFingerprint(dir)
	if err != nil {
		t.Fatalf("dirFingerprint(empty dir): %v", err)
	}
	if fpEmpty == "" {
		t.Fatal("dirFingerprint(empty dir) returned empty string")
	}

	// Adding a file changes the fingerprint.
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	fpOneFile, err := dirFingerprint(dir)
	if err != nil {
		t.Fatalf("dirFingerprint: %v", err)
	}
	if fpOneFile == fpEmpty {
		t.Error("fingerprint should change after adding a file")
	}

	// Overwriting the file with different content changes the fingerprint.
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("updated-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	fpOverwritten, err := dirFingerprint(dir)
	if err != nil {
		t.Fatalf("dirFingerprint: %v", err)
	}
	if fpOverwritten == fpOneFile {
		t.Error("fingerprint should change after overwriting a file")
	}

	// Same-size overwrite with preserved mtime is still detected (the
	// cp -p case the reviewer flagged: metadata stays identical but
	// content differs).
	filePath := filepath.Join(dir, "a.txt")
	info, infoErr := os.Stat(filePath)
	if infoErr != nil {
		t.Fatal(infoErr)
	}
	origMtime := info.ModTime()
	// Write different content of the same length.
	if err := os.WriteFile(filePath, []byte("UPDATED-CONTENT"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Restore original mtime to simulate cp -p.
	if err := os.Chtimes(filePath, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}
	fpCpP, err := dirFingerprint(dir)
	if err != nil {
		t.Fatalf("dirFingerprint: %v", err)
	}
	if fpCpP == fpOverwritten {
		t.Error("fingerprint should change after same-size overwrite with preserved mtime (cp -p)")
	}

	// Nested files are included.
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "b.txt"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	fpNested, err := dirFingerprint(dir)
	if err != nil {
		t.Fatalf("dirFingerprint: %v", err)
	}
	if fpNested == fpOverwritten {
		t.Error("fingerprint should change after adding a nested file")
	}

	// Missing directory returns an error (the walk callback receives an
	// os.ErrNotExist for the root) and an empty fingerprint.
	fp1, err1 := dirFingerprint(filepath.Join(dir, "does-not-exist"))
	if err1 == nil {
		t.Error("expected error for missing directory")
	}
	fp2, err2 := dirFingerprint(filepath.Join(dir, "does-not-exist"))
	if err2 == nil {
		t.Error("expected error for missing directory")
	}
	if fp1 != fp2 {
		t.Errorf("fingerprint of missing dir should be stable, got %s and %s", fp1, fp2)
	}
}

func TestDirFingerprint_SkipsFIFO(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "regular.txt"), []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}

	fifoPath := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Skipf("cannot create FIFO: %v", err)
	}

	fp, err := dirFingerprint(dir)
	if err != nil {
		t.Fatalf("dirFingerprint should skip FIFO, got error: %v", err)
	}
	if fp == "" {
		t.Fatal("expected non-empty fingerprint")
	}

	// Fingerprint should match a directory without the FIFO.
	dirNoFIFO := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirNoFIFO, "regular.txt"), []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	fpNoFIFO, err := dirFingerprint(dirNoFIFO)
	if err != nil {
		t.Fatal(err)
	}
	if fp != fpNoFIFO {
		t.Errorf("FIFO should not affect fingerprint: with=%s without=%s", fp, fpNoFIFO)
	}
}

func TestDirFingerprint_SymlinkInternal(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "real.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.txt", filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}

	fp, err := dirFingerprint(dir)
	if err != nil {
		t.Fatalf("dirFingerprint should include internal file symlinks, got error: %v", err)
	}
	if fp == "" {
		t.Fatal("expected non-empty fingerprint")
	}

	// Fingerprint should differ from a directory with only the real file
	// (the symlink adds another path+content entry to the hash).
	dirNoLink := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirNoLink, "real.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	fpNoLink, err := dirFingerprint(dirNoLink)
	if err != nil {
		t.Fatal(err)
	}
	if fp == fpNoLink {
		t.Error("internal file symlink should change the fingerprint")
	}
}

func TestDirFingerprint_SymlinkExternal(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "safe.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}

	_, err := dirFingerprint(dir)
	if err == nil {
		t.Fatal("expected error for external symlink in dirFingerprint")
	}
}

func TestDirFingerprint_ReturnsFirstWalkError(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a-first", "z-second"} {
		if err := os.Symlink("missing-target", filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}

	fingerprint, err := dirFingerprint(dir)
	if err == nil || !strings.Contains(err.Error(), `symlink "a-first"`) {
		t.Fatalf("dirFingerprint() error = %v, want first symlink error", err)
	}
	if fingerprint != "" {
		t.Errorf("dirFingerprint() = %q, want empty fingerprint on error", fingerprint)
	}
}

func TestDirFingerprint_SymlinkToDirectory(t *testing.T) {
	dir := t.TempDir()

	subDir := filepath.Join(dir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "file.txt"), []byte("nested"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(dir, "link-sub")); err != nil {
		t.Fatal(err)
	}

	fp, err := dirFingerprint(dir)
	if err != nil {
		t.Fatalf("dirFingerprint should skip directory symlinks, got error: %v", err)
	}

	// Fingerprint should match a directory without the symlink.
	dirNoLink := t.TempDir()
	subDir2 := filepath.Join(dirNoLink, "sub")
	if err := os.MkdirAll(subDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir2, "file.txt"), []byte("nested"), 0o644); err != nil {
		t.Fatal(err)
	}
	fpNoLink, err := dirFingerprint(dirNoLink)
	if err != nil {
		t.Fatal(err)
	}
	if fp != fpNoLink {
		t.Errorf("directory symlink should not affect fingerprint: with=%s without=%s", fp, fpNoLink)
	}
}

func TestDirFingerprint_UnreadableFile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("test requires non-root to enforce permission errors")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "readable.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("hidden"), 0o000); err != nil {
		t.Fatal(err)
	}

	_, err := dirFingerprint(dir)
	if err == nil {
		t.Error("dirFingerprint should return an error when a file is unreadable")
	}
}
