package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"nexus-core/persistence/model"
)

func (s *ControlService) dispatchHTTPControlCommand(ctx context.Context, command *model.ControlCommand, capability *model.NodeServiceCapability) error {
	if capability.Endpoint == nil || strings.TrimSpace(*capability.Endpoint) == "" {
		return ErrBadRequest("endpoint is required for http protocol")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, *capability.Endpoint, bytes.NewReader(command.ConvertedPayload))
	if err != nil {
		return WrapInternal("create control request failed", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Nexus-Command-ID", strconv.FormatUint(uint64(command.ID), 10))

	client := &http.Client{Timeout: s.controlDispatchTimeout()}
	resp, err := client.Do(req)
	if err != nil {
		return WrapInternal("send control command failed", err)
	}
	defer resp.Body.Close()

	result, err := io.ReadAll(resp.Body)
	if err != nil {
		return afterDispatch(WrapInternal("read control response failed", err))
	}
	if len(result) == 0 {
		result = []byte("{}")
	}
	if !json.Valid(result) {
		result = mustMarshalJSON(map[string]interface{}{
			"raw": string(result),
		})
	}

	// A license or service may have changed while the HTTP device ran.
	serviceDef, err := s.getEnabledControlService(ctx, command.ServiceIdentifier)
	if err != nil {
		return afterDispatch(err)
	}
	if err := s.validateControlBinding(ctx, command.NodeID, command.BindingID, "", serviceDef); err != nil {
		return afterDispatch(err)
	}
	completedAt := time.Now()
	status := ControlCommandStatusSuccess
	var errorMessage *string
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		status = ControlCommandStatusFailed
		message := resp.Status
		errorMessage = &message
	}

	event := "succeeded"
	if status == ControlCommandStatusFailed {
		event = "failed"
	}
	return afterDispatch(s.completeControlCommand(WithAuditOperator(ctx, "node-http:"+strconv.FormatUint(uint64(command.NodeID), 10)), command, status, event, errorMessage, result, &completedAt))
}
