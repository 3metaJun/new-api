package reasoning

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveClaudeDefaultLeavesHaiku5WithoutIntentUnchanged(t *testing.T) {
	t.Parallel()

	require.Equal(t, Intent{}, ResolveClaudeDefault("claude-haiku-5-5", Intent{}))
	require.Equal(t, ModeAdaptive, ResolveClaudeDefault("claude-sonnet-5", Intent{}).Mode)
}

func TestRenderClaude56AlwaysThinksAndDefaultsToMedium(t *testing.T) {
	t.Parallel()

	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		unset, err := RenderClaude(model, Intent{}, nil, 0)
		require.NoError(t, err, model)
		require.Nil(t, unset.Thinking, model)
		require.Equal(t, EffortMedium, unset.EffectiveEffort, model)

		high, err := RenderClaude(model, Intent{Mode: ModeEnabled, Effort: EffortHigh, Source: SourceSuffix}, nil, 0)
		require.NoError(t, err, model)
		require.Equal(t, "adaptive", high.Thinking.Type, model)
		require.Equal(t, EffortHigh, high.OutputEffort, model)

		// Both models answer a disabled thinking type with a 400.
		off, err := RenderClaude(model, Intent{Mode: ModeDisabled, Effort: EffortNone, Source: SourceSuffix}, nil, 0)
		require.NoError(t, err, model)
		require.Equal(t, "adaptive", off.Thinking.Type, model)
		require.Equal(t, EffortLow, off.OutputEffort, model)
	}
}
