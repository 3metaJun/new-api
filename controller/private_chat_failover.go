package controller

import (
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/gin-gonic/gin"
)

// Keep the policy on the private text path. The same endpoint also serves paid images.
var privateChatGroups = []string{"mojuan", "internal"}
var privateTextModels = []string{
	"claude-opus-5-6", "claude-sonnet-5-6", "claude-fable-5-2", "gpt-6.3-astra",
	"gemini-helium", "gemini-4-hydrogen", "gemini-4-neon", "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash",
	"gemini-2.5-flash", "google/gemini-2.5-flash", "gemini-3.5-flash", "gemini-3.6-flash", "gemini-3.7-flash",
	"gpt-5.6-luna", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-6-sol", "gpt-6-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.2-astra",
	"claude-sonnet-5", "claude-opus-5", "claude-sonnet-4-6", "claude-opus-4-6", "claude-opus-4-7", "claude-opus-4-8",
	"glm-5.3-flash", "grok-4.5", "deepseek-v4-pro", "deepseek-flash", "kimi-k3", "grok-4.6", "grok-4.7", "claude-haiku-5-5", "claude-sonnet-5-5", "claude-opus-5-5",
}

type routeKey struct {
	group   string
	model   string
	channel int
}

type circuit struct {
	failures int
	until    time.Time
	probing  bool
}

type circuitBank struct {
	mu      sync.Mutex
	entries map[routeKey]*circuit
}

var privateChatCircuits = circuitBank{entries: make(map[routeKey]*circuit)}

type channelTrial struct {
	key   routeKey
	state *circuit
}

// A fresh state pointer invalidates late completions from before a trip or probe.
func (b *circuitBank) admit(key routeKey, now time.Time) (channelTrial, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.entries[key]
	if s != nil && now.Before(s.until) {
		return channelTrial{}, false
	}
	if s == nil {
		s = &circuit{}
	} else if !s.until.IsZero() {
		// Lease the single recovery probe. A panic must not wedge the channel.
		s = &circuit{probing: true, until: now.Add(2 * time.Minute)}
	}
	b.entries[key] = s
	return channelTrial{key, s}, true
}

func (b *circuitBank) finish(trial channelTrial, status int, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.entries[trial.key]
	if s == nil || s != trial.state {
		return
	}
	switch {
	case status == http.StatusOK:
		s.failures = 0
		s.probing = false
		s.until = time.Time{}
		return
	case status == 401 || status == 402 || status == 403:
		b.entries[trial.key] = &circuit{until: now.Add(time.Minute)}
		return
	case status == 404 || status == 408 || status == 429 || status >= 500:
		s.failures++
		if s.probing || s.failures >= 3 {
			b.entries[trial.key] = &circuit{until: now.Add(30 * time.Second)}
		}
	default:
		// Cancellations and invalid client input say nothing about channel health.
		if s.probing {
			s.until = now
		}
	}
}

type privateChatRoute struct {
	group    string
	model    string
	excluded []int
	trial    channelTrial
	next     *model.Channel
}

func newPrivateChatRoute(c *gin.Context, info *relaycommon.RelayInfo) *privateChatRoute {
	if !slices.Contains(privateChatGroups, info.TokenGroup) || c.Request.URL.Path != "/v1/chat/completions" {
		return nil
	}
	base := reasoning.BaseModelName(info.OriginModelName)
	if !slices.Contains(privateTextModels, base) {
		return nil
	}
	if _, pinned, _ := service.GetChannelConstraints(c).ResolvedPin(); pinned {
		return nil
	}
	return &privateChatRoute{group: info.TokenGroup, model: base}
}

// Always take the best remaining priority. Advancing a priority index as well
// as excluding used channels would skip the next healthy fallback.
func (r *privateChatRoute) selectNext(c *gin.Context, info *relaycommon.RelayInfo) bool {
	filters := slices.Clone(service.GetChannelConstraints(c).Filters)
	for {
		eligible := append(filters, dto.ChannelFilter{Kind: dto.FilterUntried, ExcludedIDs: r.excluded})
		candidate, err := model.GetRandomSatisfiedChannel(info.TokenGroup, info.OriginModelName, 0, eligible)
		if err != nil || candidate == nil || slices.Contains(r.excluded, candidate.Id) {
			return false
		}
		if r.admit(candidate.Id) {
			r.next = candidate
			return true
		}
	}
}

func (r *privateChatRoute) admit(id int) bool {
	r.excluded = append(r.excluded, id)
	trial, ok := privateChatCircuits.admit(routeKey{group: r.group, model: r.model, channel: id}, time.Now())
	if ok {
		r.trial = trial
	}
	return ok
}

func (r *privateChatRoute) finish(status int) {
	if r != nil && r.trial.state != nil {
		privateChatCircuits.finish(r.trial, status, time.Now())
		r.trial = channelTrial{}
	}
}

func (r *privateChatRoute) failed(c *gin.Context, info *relaycommon.RelayInfo, err *types.NewAPIError, decision service.PolicyDecision) service.PolicyDecision {
	if c.Request.Context().Err() != nil {
		r.finish(0)
		return service.PolicyDecision{Action: "stop", Reason: "client_gone", Source: "system"}
	}
	status := err.StatusCode
	if err.GetErrorCode() == types.ErrorCodeDoRequestFailed {
		status = http.StatusBadGateway
	} else if err.GetErrorType() == types.ErrorTypeNewAPIError && !types.IsChannelError(err) {
		status = 0
	}
	r.finish(status)
	if decision.Action != "retry" {
		return decision
	}
	if c.Writer.Written() || info.GetSendResponseCount() > 0 {
		return service.PolicyDecision{Action: "stop", Reason: "response_started", Source: "system"}
	}
	if info.RetryIndex >= common.RetryTimes || !r.selectNext(c, info) {
		return service.PolicyDecision{Action: "stop", Reason: "no_untried_channel", Source: "routing"}
	}
	return decision
}
