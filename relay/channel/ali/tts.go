package ali

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// DashScope speech synthesis (qwen-audio, qwen-tts) behind OpenAI's /v1/audio/speech. The upstream is
// asked over SSE: its plain reply is a link to an OSS file the caller would have to fetch, while the
// stream carries the audio itself as base64 chunks, which are joined into one file here. Usage is
// the input and output tokens DashScope reports (what it bills qwen-audio by), else its characters.

type aliTTSInput struct {
	Text        string   `json:"text"`
	Voice       string   `json:"voice"`
	Format      string   `json:"format"`
	SampleRate  int      `json:"sample_rate"`
	Instruction string   `json:"instruction,omitempty"`
	Rate        *float64 `json:"rate,omitempty"`
}

type aliTTSRequest struct {
	Model string      `json:"model"`
	Input aliTTSInput `json:"input"`
}

type aliTTSEvent struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Output  struct {
		Audio struct {
			Data string `json:"data"`
		} `json:"audio"`
	} `json:"output"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		Characters   int `json:"characters"`
	} `json:"usage"`
}

var aliTTSContentTypes = map[string]string{
	"mp3": "audio/mpeg",
	"wav": "audio/wav",
	"pcm": "audio/pcm",
}

func aliTTSFormat(request dto.AudioRequest) (string, error) {
	format := strings.ToLower(strings.TrimSpace(request.ResponseFormat))
	if format == "" {
		format = "mp3"
	}
	if _, ok := aliTTSContentTypes[format]; !ok {
		return "", fmt.Errorf("response_format %q is not supported by DashScope speech synthesis (mp3, wav, pcm)", request.ResponseFormat)
	}
	return format, nil
}

// badTTSRequest marks a client mistake as a 400; the audio relay keeps a *NewAPIError as it is.
func badTTSRequest(err error) error {
	return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
}

func convertAliTTSRequest(info *relaycommon.RelayInfo, request dto.AudioRequest) (io.Reader, error) {
	// The handler answers with the whole clip, so a client asking for SSE could not read it.
	if request.StreamFormat != "" && request.StreamFormat != "audio" {
		return nil, badTTSRequest(fmt.Errorf("stream_format %q is not supported for DashScope speech synthesis; omit it", request.StreamFormat))
	}
	format, err := aliTTSFormat(request)
	if err != nil {
		return nil, badTTSRequest(err)
	}
	input := aliTTSInput{
		Text:        request.Input,
		Voice:       request.Voice,
		Format:      format,
		SampleRate:  24000,
		Instruction: request.Instructions,
	}
	if request.Speed != nil {
		if *request.Speed < 0.5 || *request.Speed > 2 {
			return nil, badTTSRequest(fmt.Errorf("speed must be between 0.5 and 2"))
		}
		input.Rate = request.Speed
	}
	body, err := common.Marshal(aliTTSRequest{Model: info.UpstreamModelName, Input: input})
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(body), nil
}

func aliTTSHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer resp.Body.Close()
	format := "mp3"
	if request, ok := info.Request.(*dto.AudioRequest); ok {
		if f, err := aliTTSFormat(*request); err == nil {
			format = f
		}
	}

	var audio bytes.Buffer
	var reported *dto.Usage
	// One event is every data line up to a blank line: workspace endpoints pretty-print the JSON
	// across several of them.
	var pending strings.Builder
	dispatch := func() *types.NewAPIError {
		payload := strings.TrimSpace(pending.String())
		pending.Reset()
		if payload == "" || payload == "[DONE]" {
			return nil
		}
		var event aliTTSEvent
		if err := common.UnmarshalJsonStr(payload, &event); err != nil {
			return types.NewError(fmt.Errorf("decode DashScope speech event: %w", err), types.ErrorCodeBadResponseBody)
		}
		if event.Code != "" {
			return types.NewErrorWithStatusCode(fmt.Errorf("DashScope speech synthesis: %s %s", event.Code, event.Message), types.ErrorCodeBadResponse, http.StatusBadGateway)
		}
		// qwen-audio models bill input and output (audio) tokens; older ones report characters only.
		if u := event.Usage; u.InputTokens > 0 || u.OutputTokens > 0 {
			reported = &dto.Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, TotalTokens: u.InputTokens + u.OutputTokens}
		} else if u.Characters > 0 {
			reported = &dto.Usage{PromptTokens: u.Characters, TotalTokens: u.Characters}
		}
		if event.Output.Audio.Data == "" {
			return nil
		}
		chunk, err := base64.StdEncoding.DecodeString(event.Output.Audio.Data)
		if err != nil {
			return types.NewError(fmt.Errorf("decode DashScope audio chunk: %w", err), types.ErrorCodeBadResponseBody)
		}
		audio.Write(chunk)
		return nil
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			if apiErr := dispatch(); apiErr != nil {
				return nil, apiErr
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			pending.WriteString(strings.TrimPrefix(line, "data:"))
			pending.WriteByte('\n')
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, types.NewError(fmt.Errorf("read DashScope speech stream: %w", err), types.ErrorCodeReadResponseBodyFailed)
	}
	if apiErr := dispatch(); apiErr != nil {
		return nil, apiErr
	}
	if audio.Len() == 0 {
		return nil, types.NewErrorWithStatusCode(fmt.Errorf("DashScope speech synthesis returned no audio"), types.ErrorCodeBadResponse, http.StatusBadGateway)
	}

	c.Data(http.StatusOK, aliTTSContentTypes[format], audio.Bytes())

	// Bill what DashScope reports; the local character estimate only stands in when it reports nothing.
	if reported == nil {
		common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		estimate := info.GetEstimatePromptTokens()
		reported = &dto.Usage{PromptTokens: estimate, TotalTokens: estimate}
	}
	return reported, nil
}
