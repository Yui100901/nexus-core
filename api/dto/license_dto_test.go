package dto

import (
	"encoding/json"
	"testing"
)

func TestLicensePatchUnmarshal(t *testing.T) {
	var cmd UpdateLicenseCommand
	if err := json.Unmarshal([]byte(`{"max_nodes":0,"feature_mask":"","remark":null}`), &cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.MaxNodes == nil || *cmd.MaxNodes != 0 || cmd.MaxConcurrent != nil ||
		cmd.FeatureMask == nil || *cmd.FeatureMask != "" || cmd.Remark != nil || !cmd.ClearRemark {
		t.Fatal("did not preserve omitted and explicit fields")
	}
	if err := json.Unmarshal([]byte(`{"remark":""}`), &cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.MaxNodes != nil || cmd.FeatureMask != nil || cmd.ClearRemark || cmd.Remark == nil || *cmd.Remark != "" {
		t.Fatal("empty remark or omitted fields were lost")
	}
	for _, invalid := range []string{
		`{"max_nodes":null}`, `{"max_concurrent":null}`, `{"feature_mask":null}`,
		`{"max_nodes":1.5}`, `{"remark":true}`, `{"feature_mask":12}`,
	} {
		if err := json.Unmarshal([]byte(invalid), &cmd); err == nil {
			t.Errorf("invalid patch accepted: %s", invalid)
		}
	}
}
