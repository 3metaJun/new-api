package ali

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func aliTTSResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
}

// Workspace endpoints spread one event's JSON over several data lines; the chunks join into one file
// and the input and output tokens DashScope reports are what gets billed.
func TestAliTTSHandlerJoinsChunksAndBillsReportedTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	info := &relaycommon.RelayInfo{Request: &dto.AudioRequest{ResponseFormat: "mp3"}}

	stream := "data:{\"output\":{\"audio\":\n" +
		"data:{\"data\":\"SUQz\"}}}\n\n" +
		"data:{\"output\":{\"audio\":{\"data\":\"AQID\"}},\"usage\":{\"input_tokens\":10,\"output_tokens\":25,\"characters\":19}}\n\n"
	usage, apiErr := aliTTSHandler(c, aliTTSResponse(stream), info)

	require.Nil(t, apiErr)
	assert.Equal(t, "audio/mpeg", recorder.Header().Get("Content-Type"))
	assert.Equal(t, []byte{'I', 'D', '3', 1, 2, 3}, recorder.Body.Bytes())
	assert.Equal(t, 10, usage.PromptTokens)
	assert.Equal(t, 25, usage.CompletionTokens)
}

func TestAliTTSHandlerFailsOnUpstreamErrorEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	info := &relaycommon.RelayInfo{Request: &dto.AudioRequest{}}

	stream := "data:{\"code\":\"InvalidParameter\",\"message\":\"voice not found\"}\n\n"
	usage, apiErr := aliTTSHandler(c, aliTTSResponse(stream), info)

	require.NotNil(t, apiErr)
	assert.Nil(t, usage)
	assert.Contains(t, apiErr.Error(), "voice not found")
	assert.Equal(t, 0, recorder.Body.Len())
}

func TestConvertAliTTSRequestRejectsClientMistakesWith400(t *testing.T) {
	info := &relaycommon.RelayInfo{}
	tooFast := 3.0
	for name, request := range map[string]dto.AudioRequest{
		"sse":   {Input: "雪", Voice: "anmingyuan_v3.1", StreamFormat: "sse"},
		"opus":  {Input: "雪", Voice: "anmingyuan_v3.1", ResponseFormat: "opus"},
		"speed": {Input: "雪", Voice: "anmingyuan_v3.1", Speed: &tooFast},
	} {
		_, err := convertAliTTSRequest(info, request)
		apiErr := types.NewError(err, types.ErrorCodeConvertRequestFailed)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode, name)
	}
}
