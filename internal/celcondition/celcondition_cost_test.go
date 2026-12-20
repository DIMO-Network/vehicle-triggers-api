package celcondition

import (
	"strings"
	"testing"
	"time"

	"github.com/DIMO-Network/model-garage/pkg/vss"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/signals"
	"github.com/stretchr/testify/require"
)

// nestedBomb is 10^depth comprehension steps, each allocating a list.
func nestedBomb(depth int) string {
	list := "[0,1,2,3,4,5,6,7,8,9]"
	vars := []string{"a", "b", "c", "d", "e", "f", "g", "h"}[:depth]
	expr := strings.Join(vars, "+")
	for i := depth - 1; i >= 0; i-- {
		expr = list + ".map(" + vars[i] + ", " + expr + ")"
	}
	return expr
}

func TestPrepareEventCondition_RejectsExpensiveCondition(t *testing.T) {
	start := time.Now()
	_, err := PrepareEventCondition("size(" + nestedBomb(7) + ") > 0")
	require.Error(t, err)
	require.Less(t, time.Since(start), time.Second)
}

func TestEvaluateEventCondition_StopsExpensiveCondition(t *testing.T) {
	// Cheap at registration (name is ""), expensive on a matching event.
	prg, err := PrepareEventCondition(`name == "behavior.harshBraking" ? size(` + nestedBomb(7) + `) > 0 : true`)
	require.NoError(t, err)

	start := time.Now()
	_, err = EvaluateEventCondition(prg, &vss.Event{Data: vss.EventData{Name: "behavior.harshBraking"}}, nil)
	require.Error(t, err)
	require.Less(t, time.Since(start), time.Second)
}

func TestEvaluateSignalCondition_StopsExpensiveCondition(t *testing.T) {
	prg, err := PrepareSignalCondition(`valueNumber > 1.0 ? size(`+nestedBomb(7)+`) > 0 : true`, signals.NumberType)
	require.NoError(t, err)

	start := time.Now()
	_, err = EvaluateSignalCondition(prg, &vss.Signal{Data: vss.SignalData{ValueNumber: 2}}, nil, signals.NumberType)
	require.Error(t, err)
	require.Less(t, time.Since(start), time.Second)
}

func TestPrepareEventCondition_OrdinaryConditionsStillWork(t *testing.T) {
	for _, c := range []string{
		`name == "behavior.harshBraking"`,
		`durationNs > 1000000000 && name != previousName`,
		`metadata.contains("x") || source == previousSource`,
	} {
		_, err := PrepareEventCondition(c)
		require.NoError(t, err, c)
	}
}
