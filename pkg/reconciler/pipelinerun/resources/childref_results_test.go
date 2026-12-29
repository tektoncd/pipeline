package resources

import (
	"testing"

	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
)

func TestChildRefCopiesTaskRunResults(t *testing.T) {
	task := &ResolvedPipelineTask{PipelineTask: &v1.PipelineTask{Name: "test"}}
	taskRun := &v1.TaskRun{}
	taskRun.Name = "test-run"
	taskRun.Status.Results = []v1.TaskRunResult{{
		Name:  "TEST_OUTPUT",
		Type:  v1.ResultsTypeString,
		Value: v1.ResultValue{Type: v1.ParamTypeString, StringVal: "failed"},
	}}

	ref := task.getChildRefForTaskRun(taskRun)
	if len(ref.Results) != 1 {
		t.Fatalf("got %d results", len(ref.Results))
	}
	if ref.Results[0].Name != "TEST_OUTPUT" || ref.Results[0].Value.StringVal != "failed" {
		t.Fatalf("results = %+v", ref.Results)
	}
	if ref.PipelineTaskName != "test" || ref.Name != "test-run" {
		t.Fatalf("ref = %+v", ref)
	}
}
