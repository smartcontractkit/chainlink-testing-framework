package concurrency

import (
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestExecuteSimpleNegativeRepeatTimes(t *testing.T) {
	exec := NewConcurrentExecutor[int, simpleTestResult, NoTaskType](zerolog.Nop())
	res, err := exec.ExecuteSimple(2, -1, func(resultCh chan simpleTestResult, errorCh chan error, executorNum int) {
		resultCh <- simpleTestResult{val: 1}
	})
	require.NoError(t, err)
	require.Empty(t, res)
}

type simpleTestResult struct{ val int }

func (r simpleTestResult) GetResult() int { return r.val }
