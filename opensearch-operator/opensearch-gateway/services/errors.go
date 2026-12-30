package services

import (
	"errors"
	"fmt"
)

var (
	ErrClusterAllocationExplainOperation = errors.New("cluster allocation explain failed")
	ErrClusterHealthOperation            = errors.New("cluster health failed")
	ErrClusterSettingsOperation          = errors.New("cluster settings failed")
	ErrIndexSettingsOperation            = errors.New("index settings failed")
	ErrCatAllocationOperation            = errors.New("cat allocation failed")
	ErrCatIndicesOperation               = errors.New("cat indices failed")
	ErrCatShardsOperation                = errors.New("cat shards failed")
	ErrVotingConfigExclusionsOperation   = errors.New("voting config exclusions failed")
)

func ErrClusterAllocationExplainGetFailed(resp string) error {
	return fmt.Errorf("get error %w: %s", ErrClusterAllocationExplainOperation, resp)
}

func ErrClusterHealthGetFailed(resp string) error {
	return fmt.Errorf("get error %w: %s", ErrClusterHealthOperation, resp)
}

func ErrClusterSettingsGetFailed(resp string) error {
	return fmt.Errorf("get error %w: %s", ErrClusterSettingsOperation, resp)
}

func ErrClusterSettingsPutFailed(resp string) error {
	return fmt.Errorf("put error %w: %s", ErrClusterSettingsOperation, resp)
}

func ErrIndexSettingsGetFailed(resp string) error {
	return fmt.Errorf("get error %w: %s", ErrIndexSettingsOperation, resp)
}

func ErrCatAllocationFailed(resp string) error {
	return fmt.Errorf("%w: %s", ErrCatAllocationOperation, resp)
}

func ErrCatIndicesFailed(resp string) error {
	return fmt.Errorf("%w: %s", ErrCatIndicesOperation, resp)
}

func ErrCatShardsFailed(resp string) error {
	return fmt.Errorf("%w: %s", ErrCatShardsOperation, resp)
}

func ErrVotingConfigExclusionsFailed(resp string) error {
	return fmt.Errorf("%w: %s", ErrVotingConfigExclusionsOperation, resp)
}
