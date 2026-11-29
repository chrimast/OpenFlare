// Copyright 2026 Arctel.net
// SPDX-License-Identifier: Apache-2.0

package pages

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"Wavelet/core/contracts"
	"Wavelet/openflare/plugins/server/kernel/repository"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func newPagesTestRouter() http.Handler {
	r := testhelper.NewTestGinEngine()
	r.GET("/pages", ListProjectsHandler)
	r.POST("/pages", CreateProjectHandler)
	r.GET("/pages/:id", GetProjectHandler)
	return r
}

func doPagesRequest(router http.Handler, method, path string, payload any) *httptest.ResponseRecorder {
	var body bytes.Buffer
	if payload != nil {
		_ = json.NewEncoder(&body).Encode(payload)
	}
	req := httptest.NewRequest(method, path, &body)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestPagesHandlerErrorMappingAndDBSanitization(t *testing.T) {
	cleanup := setupPagesTestDB(t)
	defer cleanup()
	router := newPagesTestRouter()

	invalid := doPagesRequest(router, http.MethodPost, "/pages", Input{Name: "  "})
	assert.Equal(t, http.StatusBadRequest, invalid.Code, invalid.Body.String())
	assert.Contains(t, invalid.Body.String(), errPagesNameRequired)

	missing := doPagesRequest(router, http.MethodGet, "/pages/99999", nil)
	assert.Equal(t, http.StatusNotFound, missing.Code, missing.Body.String())
	assert.Contains(t, missing.Body.String(), errPagesProjectNotFound)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/d/pages/1/deployments/upload", &requestBody)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = req
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatUint(uint64(project.ID), 10)}}
	c.Set(contracts.AuthUserIDKey, uint64(42))

	UploadDeploymentHandler(c)
	assert.Equal(t, http.StatusOK, recorder.Code)
	deployments, err := repository.ListPagesDeployments(t.Context(), project.ID)
	require.NoError(t, err)
	require.Len(t, deployments, 1)
	assert.Equal(t, "user:42", deployments[0].CreatedBy)
}

func TestUploadDeploymentFromURLHandlerRecordsCurrentUserActor(t *testing.T) {
	cleanup := setupPagesTestDB(t)
	defer cleanup()
	_, disableStorage := setupPagesStorageMock(t)
	defer disableStorage()

	project, err := CreateProject(t.Context(), Input{Name: "Actor URL", Slug: "actor-url", Enabled: true})
	require.NoError(t, err)
	packageBytes := testPagesZip(t, map[string]string{"index.html": "ok"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="site.zip"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(packageBytes)
	}))
	defer server.Close()

	body, err := json.Marshal(UploadFromURLInput{URL: server.URL + "/site.zip"})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/d/pages/1/deployments/upload-from-url", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = req
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(project.ID)}}
	c.Set(contracts.AuthUserIDKey, uint64(77))

	UploadDeploymentFromURLHandler(c)
	assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	deployments, err := repository.ListPagesDeployments(t.Context(), project.ID)
	require.NoError(t, err)
	require.Len(t, deployments, 1)
	assert.Equal(t, "user:77", deployments[0].CreatedBy)
}

func TestCurrentPagesActorRejectsMissingUser(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	actor, ok := currentPagesActor(c)
	assert.False(t, ok)
	assert.Empty(t, actor)
	assert.True(t, c.IsAborted())
}
