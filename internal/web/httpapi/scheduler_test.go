package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"renart/internal/web/scheduler"
)

type schedulerHandlerStub struct {
	updateCalls       int
	updatePipelineID  string
	updateRequest     scheduler.UpdateScheduleRequest
	triggerCalls      int
	triggerPipelineID string
	triggerRequest    scheduler.TriggerRequest
	updateErr         error
	triggerErr        error
	runPlan           scheduler.PipelineRunPlan
	hasRunPlan        bool
	runPlanErr        error
	runUnits          []scheduler.PipelineRunUnit
	runReexecution    scheduler.PipelineRunReexecution
	reexecuteCalls    int
	resume            scheduler.PipelineRunResume
	resumeCalls       int
	resumeRunID       string
	resumeErr         error
	resumeLookupErr   error
	reexecuteRunID    string
	reexecuteErr      error
	cancelCalls       int
	cancelRunID       string
	cancelErr         error
}

func (s *schedulerHandlerStub) ListSchedules(context.Context) ([]scheduler.PipelineSchedule, error) {
	return nil, nil
}

func (s *schedulerHandlerStub) GetPipelineSchedule(context.Context, string) (scheduler.PipelineSchedule, error) {
	return scheduler.PipelineSchedule{}, nil
}

func (s *schedulerHandlerStub) UpdatePipelineSchedule(_ context.Context, pipelineID string, req scheduler.UpdateScheduleRequest) (scheduler.PipelineSchedule, error) {
	s.updateCalls++
	s.updatePipelineID = pipelineID
	s.updateRequest = req
	return scheduler.PipelineSchedule{}, s.updateErr
}

func (s *schedulerHandlerStub) TriggerPipeline(_ context.Context, pipelineID string, req scheduler.TriggerRequest) (scheduler.PipelineRun, error) {
	s.triggerCalls++
	s.triggerPipelineID = pipelineID
	s.triggerRequest = req
	if s.triggerErr != nil {
		return scheduler.PipelineRun{}, s.triggerErr
	}
	return scheduler.PipelineRun{ID: "run-id", Trigger: scheduler.RunTriggerManual}, nil
}

func (s *schedulerHandlerStub) ListRuns(context.Context, scheduler.RunFilter) (scheduler.RunList, error) {
	return scheduler.RunList{}, nil
}

func (s *schedulerHandlerStub) GetRun(context.Context, string) (scheduler.PipelineRun, []scheduler.LogLine, []scheduler.PipelineRunStep, error) {
	return scheduler.PipelineRun{}, nil, nil, nil
}

func (s *schedulerHandlerStub) GetRunPlan(context.Context, string) (scheduler.PipelineRunPlan, bool, error) {
	return s.runPlan, s.hasRunPlan, s.runPlanErr
}

func (s *schedulerHandlerStub) ListRunUnits(context.Context, string) ([]scheduler.PipelineRunUnit, error) {
	return s.runUnits, nil
}

func (s *schedulerHandlerStub) GetRunReexecution(context.Context, string) (scheduler.PipelineRunReexecution, error) {
	return s.runReexecution, nil
}

func (s *schedulerHandlerStub) GetRunResume(context.Context, string, scheduler.PipelineRunReexecution) (scheduler.PipelineRunResume, error) {
	if s.resumeLookupErr != nil {
		return scheduler.PipelineRunResume{}, s.resumeLookupErr
	}
	return s.resume, nil
}

func (s *schedulerHandlerStub) ResumeRun(_ context.Context, runID string) (scheduler.PipelineRun, error) {
	s.resumeCalls++
	s.resumeRunID = runID
	if s.resumeErr != nil {
		return scheduler.PipelineRun{}, s.resumeErr
	}
	return scheduler.PipelineRun{ID: "resumed-run", Trigger: scheduler.RunTriggerManual}, nil
}

func (s *schedulerHandlerStub) ReexecuteRun(_ context.Context, runID string) (scheduler.PipelineRun, error) {
	s.reexecuteCalls++
	s.reexecuteRunID = runID
	if s.reexecuteErr != nil {
		return scheduler.PipelineRun{}, s.reexecuteErr
	}
	return scheduler.PipelineRun{ID: "reexecuted-run", Trigger: scheduler.RunTriggerManual}, nil
}

func (s *schedulerHandlerStub) CancelRun(_ context.Context, runID string) (scheduler.PipelineRun, error) {
	s.cancelCalls++
	s.cancelRunID = runID
	if s.cancelErr != nil {
		return scheduler.PipelineRun{}, s.cancelErr
	}
	return scheduler.PipelineRun{ID: runID, Status: scheduler.RunStatusCancelled}, nil
}

func TestHandleTriggerPipelineRejectsInvalidOrClientOwnedContext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
	}{
		{name: "malformed JSON", body: `{"environment":`},
		{name: "client-owned trigger", body: `{"trigger":"schedule"}`},
		{name: "multiple objects", body: `{}` + "\n" + `{}`},
		{name: "null", body: `null`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stub := &schedulerHandlerStub{}
			response := triggerRequest(stub, strings.NewReader(tt.body))

			assert.Equal(t, http.StatusBadRequest, response.Code)
			assert.Contains(t, response.Body.String(), "invalid_request_body")
			assert.Zero(t, stub.triggerCalls)
		})
	}
}

func TestHandleGetRunIncludesReviewedPlanWhenPresent(t *testing.T) {
	t.Parallel()
	stub := &schedulerHandlerStub{
		runReexecution: scheduler.PipelineRunReexecution{
			Mode: scheduler.PipelineRunReexecutionExact, Selection: "all", ExecutionUnits: 1,
		},
		hasRunPlan: true,
		runUnits: []scheduler.PipelineRunUnit{{
			Position: 0, AssetName: "analytics.orders", Status: scheduler.PipelineRunUnitQueued,
		}},
		runPlan: scheduler.PipelineRunPlan{
			Version:  scheduler.PipelineRunPlanVersionV1,
			PlanID:   strings.Repeat("a", 64),
			Artifact: []byte(`{"id":"reviewed-plan"}`),
		},
	}
	router := chi.NewRouter()
	RegisterSchedulerRoutes(router, &SchedulerAPI{Service: stub})
	request := httptest.NewRequest(http.MethodGet, "/api/runs/run-id", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	require.Equal(t, http.StatusOK, response.Code)
	assert.Contains(t, response.Body.String(), `"plan":{"version":1`)
	assert.Contains(t, response.Body.String(), `"artifact":{"id":"reviewed-plan"}`)
	assert.Contains(t, response.Body.String(), `"units":[{"position":0`)
	assert.Contains(t, response.Body.String(), `"reexecution":{"mode":"exact","selection":"all","execution_units":1}`)
}

func TestHandleGetRunStillLoadsWhenTheResumeLookupFails(t *testing.T) {
	t.Parallel()
	stub := &schedulerHandlerStub{resumeLookupErr: errors.New("writer ledger unavailable")}
	router := chi.NewRouter()
	RegisterSchedulerRoutes(router, &SchedulerAPI{Service: stub})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/runs/run-id", nil))

	require.Equal(t, http.StatusOK, response.Code)
	assert.Contains(t, response.Body.String(), `"resume":null`, "the run stays readable; only the resume action is hidden")
}

func TestHandleReexecuteRunRequiresEmptyObjectAndReturnsAcceptedRun(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`null`, `{"unexpected":true}`, `{}` + "\n" + `{}`} {
		stub := &schedulerHandlerStub{}
		response := reexecuteRequest(stub, body)
		assert.Equal(t, http.StatusBadRequest, response.Code)
		assert.Contains(t, response.Body.String(), `"code":"invalid_request_body"`)
		assert.Zero(t, stub.reexecuteCalls)
	}

	stub := &schedulerHandlerStub{}
	response := reexecuteRequest(stub, `{}`)
	require.Equal(t, http.StatusAccepted, response.Code)
	assert.Equal(t, 1, stub.reexecuteCalls)
	assert.Equal(t, "original-run", stub.reexecuteRunID)
	assert.Contains(t, response.Body.String(), `"id":"reexecuted-run"`)
}

func TestHandleReexecuteRunReportsUnavailableAndActiveConflicts(t *testing.T) {
	t.Parallel()
	unavailable := &scheduler.ExactReexecutionUnavailableError{Reason: "the source changed"}
	response := reexecuteRequest(&schedulerHandlerStub{reexecuteErr: unavailable}, `{}`)
	require.Equal(t, http.StatusConflict, response.Code)
	assert.Contains(t, response.Body.String(), `"code":"exact_reexecution_unavailable"`)
	assert.Contains(t, response.Body.String(), `"reason":"the source changed"`)

	active := &scheduler.PipelineRunActiveError{PipelineID: "pipeline-id", ActiveRunID: "active-run"}
	response = reexecuteRequest(&schedulerHandlerStub{reexecuteErr: active}, `{}`)
	require.Equal(t, http.StatusConflict, response.Code)
	assert.Contains(t, response.Body.String(), `"code":"pipeline_run_active"`)
	assert.Contains(t, response.Body.String(), `"active_run_id":"active-run"`)
}

func TestHandleResumeRunRequiresEmptyObjectAndReturnsAcceptedRun(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`null`, `{"unexpected":true}`, `{}` + "\n" + `{}`} {
		stub := &schedulerHandlerStub{}
		response := resumeRequest(stub, body)
		assert.Equal(t, http.StatusBadRequest, response.Code)
		assert.Contains(t, response.Body.String(), `"code":"invalid_request_body"`)
		assert.Zero(t, stub.resumeCalls)
	}

	stub := &schedulerHandlerStub{}
	response := resumeRequest(stub, `{}`)
	require.Equal(t, http.StatusAccepted, response.Code)
	assert.Equal(t, 1, stub.resumeCalls)
	assert.Equal(t, "failed-run", stub.resumeRunID)
	assert.Contains(t, response.Body.String(), `"id":"resumed-run"`)
}

func TestHandleResumeRunReportsUnavailableAndActiveConflicts(t *testing.T) {
	t.Parallel()
	unavailable := &scheduler.RunResumeUnavailableError{Reason: "analytics.orders was written by another run since it completed"}
	response := resumeRequest(&schedulerHandlerStub{resumeErr: unavailable}, `{}`)
	require.Equal(t, http.StatusConflict, response.Code)
	assert.Contains(t, response.Body.String(), `"code":"run_resume_unavailable"`)
	assert.Contains(t, response.Body.String(), `"reason":"analytics.orders was written by another run since it completed"`)

	active := &scheduler.PipelineRunActiveError{PipelineID: "pipeline-id", ActiveRunID: "active-run"}
	response = resumeRequest(&schedulerHandlerStub{resumeErr: active}, `{}`)
	require.Equal(t, http.StatusConflict, response.Code)
	assert.Contains(t, response.Body.String(), `"code":"pipeline_run_active"`)

	response = resumeRequest(&schedulerHandlerStub{resumeErr: scheduler.ErrSchedulerNotOwner}, `{}`)
	require.Equal(t, http.StatusConflict, response.Code)
	assert.Contains(t, response.Body.String(), `"code":"scheduler_not_owner"`)
}

func TestHandleGetRunIncludesTheResumeCapability(t *testing.T) {
	t.Parallel()
	stub := &schedulerHandlerStub{resume: scheduler.PipelineRunResume{
		Applicable: true, Available: true, ReusedUnits: 2, RunUnits: 1, InterruptedUnits: 1,
	}}
	router := chi.NewRouter()
	RegisterSchedulerRoutes(router, &SchedulerAPI{Service: stub})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/runs/run-id", nil))

	require.Equal(t, http.StatusOK, response.Code)
	assert.Contains(t, response.Body.String(), `"resume":{"applicable":true,"available":true,"reused_units":2,"run_units":1,"interrupted_units":1}`)
}

func TestHandleCancelRunRequiresEmptyObjectAndReturnsAcceptedRun(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`null`, `{"unexpected":true}`, `{}` + "\n" + `{}`} {
		stub := &schedulerHandlerStub{}
		response := cancelRunRequest(stub, body)
		assert.Equal(t, http.StatusBadRequest, response.Code)
		assert.Contains(t, response.Body.String(), `"code":"invalid_request_body"`)
		assert.Zero(t, stub.cancelCalls)
	}

	stub := &schedulerHandlerStub{}
	response := cancelRunRequest(stub, `{}`)
	require.Equal(t, http.StatusAccepted, response.Code)
	assert.Equal(t, 1, stub.cancelCalls)
	assert.Equal(t, "active-run", stub.cancelRunID)
	assert.Contains(t, response.Body.String(), `"status":"cancelled"`)
}

func TestHandleCancelRunReportsUnavailableConflict(t *testing.T) {
	t.Parallel()
	response := cancelRunRequest(&schedulerHandlerStub{
		cancelErr: &scheduler.RunCancellationUnavailableError{Reason: "the run has already finished"},
	}, `{}`)
	require.Equal(t, http.StatusConflict, response.Code)
	assert.Contains(t, response.Body.String(), `"code":"run_cancellation_unavailable"`)
	assert.Contains(t, response.Body.String(), `"reason":"the run has already finished"`)
}

func TestHandleUpdatePipelineScheduleRequiresOneStrictJSONObject(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		body string
	}{
		{name: "malformed JSON", body: `{"enabled":`},
		{name: "unknown field", body: `{"enabled":true,"unexpected":true}`},
		{name: "multiple objects", body: `{}` + "\n" + `{}`},
		{name: "null", body: `null`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stub := &schedulerHandlerStub{}
			response := updateScheduleRequest(stub, tt.body)

			assert.Equal(t, http.StatusBadRequest, response.Code)
			assert.Contains(t, response.Body.String(), "invalid_request_body")
			assert.Zero(t, stub.updateCalls)
		})
	}
}

func TestHandleUpdatePipelineScheduleAcceptsDeclaredContext(t *testing.T) {
	t.Parallel()

	stub := &schedulerHandlerStub{}
	response := updateScheduleRequest(stub, `{"enabled":true,"schedule":"@daily","timezone":"UTC","catchup":true}`)

	require.Equal(t, http.StatusOK, response.Code)
	assert.Equal(t, 1, stub.updateCalls)
	assert.Equal(t, "pipeline-id", stub.updatePipelineID)
	assert.Equal(t, scheduler.UpdateScheduleRequest{
		Enabled: true, Schedule: "@daily", Timezone: "UTC", Catchup: true,
	}, stub.updateRequest)
}

func TestHandleTriggerPipelineAcceptsStrictContextAndEmptyBody(t *testing.T) {
	t.Parallel()

	stub := &schedulerHandlerStub{}
	response := triggerRequest(stub, strings.NewReader(`{"environment":"dev","start":"2026-07-16T08:00:00Z","end":"2026-07-16T09:00:00Z","full_refresh":true,"sensor_mode":"skip"}`))

	require.Equal(t, http.StatusAccepted, response.Code)
	assert.Equal(t, 1, stub.triggerCalls)
	assert.Equal(t, "pipeline-id", stub.triggerPipelineID)
	assert.Equal(t, "dev", stub.triggerRequest.Environment)
	assert.True(t, stub.triggerRequest.FullRefresh)
	assert.Equal(t, "skip", stub.triggerRequest.SensorMode)

	emptyStub := &schedulerHandlerStub{}
	emptyResponse := triggerRequest(emptyStub, nil)
	require.Equal(t, http.StatusAccepted, emptyResponse.Code)
	assert.Equal(t, 1, emptyStub.triggerCalls)

	legacyStub := &schedulerHandlerStub{}
	legacyResponse := triggerRequest(legacyStub, strings.NewReader(`{"trigger":"manual"}`))
	require.Equal(t, http.StatusAccepted, legacyResponse.Code)
	assert.Equal(t, 1, legacyStub.triggerCalls)
	assert.Empty(t, legacyStub.triggerRequest.LegacyTrigger)
}

func TestSchedulerMutationsReportFollowerAsConflict(t *testing.T) {
	t.Parallel()
	notOwner := fmt.Errorf("%w: managed by another process", scheduler.ErrSchedulerNotOwner)

	updateStub := &schedulerHandlerStub{updateErr: notOwner}
	updateRouter := chi.NewRouter()
	RegisterSchedulerRoutes(updateRouter, &SchedulerAPI{Service: updateStub})
	updateRequest := httptest.NewRequest(http.MethodPut, "/api/pipelines/pipeline-id/schedule", strings.NewReader(`{"enabled":true,"schedule":"@daily"}`))
	updateResponse := httptest.NewRecorder()
	updateRouter.ServeHTTP(updateResponse, updateRequest)
	assert.Equal(t, http.StatusConflict, updateResponse.Code)
	assert.Contains(t, updateResponse.Body.String(), `"code":"scheduler_not_owner"`)

	triggerStub := &schedulerHandlerStub{triggerErr: notOwner}
	triggerResponse := triggerRequest(triggerStub, strings.NewReader(`{"source":"working_tree"}`))
	assert.Equal(t, http.StatusConflict, triggerResponse.Code)
	assert.Contains(t, triggerResponse.Body.String(), `"code":"scheduler_not_owner"`)
}

func TestTriggerPipelineReportsActiveRunConflictWithRunID(t *testing.T) {
	t.Parallel()
	stub := &schedulerHandlerStub{triggerErr: &scheduler.PipelineRunActiveError{
		PipelineID:  "pipeline-id",
		ActiveRunID: "active-run-id",
	}}

	response := triggerRequest(stub, strings.NewReader(`{"source":"working_tree"}`))

	require.Equal(t, http.StatusConflict, response.Code)
	assert.JSONEq(t, `{
		"status":"error",
		"error":{
			"code":"pipeline_run_active",
			"message":"pipeline pipeline-id execution conflicts with active run active-run-id",
			"details":{"pipeline_id":"pipeline-id","active_run_id":"active-run-id"}
		}
	}`, response.Body.String())
}

func triggerRequest(stub *schedulerHandlerStub, body io.Reader) *httptest.ResponseRecorder {
	router := chi.NewRouter()
	RegisterSchedulerRoutes(router, &SchedulerAPI{Service: stub})
	request := httptest.NewRequest(http.MethodPost, "/api/pipelines/pipeline-id/trigger", body)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func updateScheduleRequest(stub *schedulerHandlerStub, body string) *httptest.ResponseRecorder {
	router := chi.NewRouter()
	RegisterSchedulerRoutes(router, &SchedulerAPI{Service: stub})
	request := httptest.NewRequest(http.MethodPut, "/api/pipelines/pipeline-id/schedule", strings.NewReader(body))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func reexecuteRequest(stub *schedulerHandlerStub, body string) *httptest.ResponseRecorder {
	router := chi.NewRouter()
	RegisterSchedulerRoutes(router, &SchedulerAPI{Service: stub})
	request := httptest.NewRequest(http.MethodPost, "/api/runs/original-run/reexecute", strings.NewReader(body))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func resumeRequest(stub *schedulerHandlerStub, body string) *httptest.ResponseRecorder {
	router := chi.NewRouter()
	RegisterSchedulerRoutes(router, &SchedulerAPI{Service: stub})
	request := httptest.NewRequest(http.MethodPost, "/api/runs/failed-run/resume", strings.NewReader(body))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func cancelRunRequest(stub *schedulerHandlerStub, body string) *httptest.ResponseRecorder {
	router := chi.NewRouter()
	RegisterSchedulerRoutes(router, &SchedulerAPI{Service: stub})
	request := httptest.NewRequest(http.MethodPost, "/api/runs/active-run/cancel", strings.NewReader(body))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}
