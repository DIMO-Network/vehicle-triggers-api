package webhook

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateCondition_Length(t *testing.T) {
	long := "name == \"" + strings.Repeat("x", MaxConditionLength) + "\""
	require.Error(t, validateServiceAndMetricNameAndCondition("events", "behavior.harshBraking", long))
	require.NoError(t, validateServiceAndMetricNameAndCondition("events", "behavior.harshBraking", `name == "behavior.harshBraking"`))
}
