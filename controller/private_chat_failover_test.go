package controller

import (
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPrivateChatOneProbeAndRecovery(t *testing.T) {
	b := circuitBank{entries: make(map[routeKey]*circuit)}
	key := routeKey{"internal", "gemini-3.8-flash", 69}
	now := time.Unix(1000, 0)
	late, _ := b.admit(key, now)
	for _, code := range []int{503, 429, 200, 500, 400, 503, 0, 503} {
		ticket, ok := b.admit(key, now)
		require.True(t, ok)
		b.finish(ticket, code, now)
	}
	b.finish(late, 200, now)
	_, ok := b.admit(key, now.Add(29*time.Second))
	require.False(t, ok)
	var wins atomic.Int32
	var probe channelTrial
	var wg sync.WaitGroup
	now = now.Add(30 * time.Second)
	for range 25 {
		wg.Go(func() {
			if trial, ok := b.admit(key, now); ok {
				if wins.Add(1) == 1 {
					probe = trial
				}
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, wins.Load())
	b.finish(probe, 503, now)
	_, ok = b.admit(key, now.Add(29*time.Second))
	require.False(t, ok)
	now = now.Add(30 * time.Second)
	trial, ok := b.admit(key, now)
	require.True(t, ok)
	b.finish(trial, 200, now)
	for range 3 {
		_, ok = b.admit(key, now)
		require.True(t, ok)
	}
}

func TestPrivateChatPaymentFailureIsolation(t *testing.T) {
	b := circuitBank{entries: make(map[routeKey]*circuit)}
	key := routeKey{"internal", "gemini-3.8-flash", 69}
	now := time.Unix(1000, 0)
	ticket, _ := b.admit(key, now)
	b.finish(ticket, 402, now)
	_, ok := b.admit(key, now.Add(59*time.Second))
	require.False(t, ok)
	for _, other := range []routeKey{{"mojuan", key.model, 69}, {"internal", key.model, 61}, {"internal", "gpt-6-luna", 69}} {
		_, ok = b.admit(other, now)
		require.True(t, ok)
	}
	now = now.Add(time.Minute)
	probe, ok := b.admit(key, now)
	require.True(t, ok)
	b.finish(probe, 0, now)
	_, ok = b.admit(key, now)
	require.True(t, ok)
}

func TestPrivateChatExhaustion(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}))
	previous, cache := model.DB, common.MemoryCacheEnabled
	initModelListColumnNames(t)
	model.DB = db
	t.Cleanup(func() {
		model.DB, common.MemoryCacheEnabled = previous, cache
		require.NoError(t, sqlDB.Close())
	})
	const name = "gemini-3.8-flash"
	for i, priority := range []int64{100, 99, 98, 110} {
		group := "mojuan"
		if i == 3 {
			group = "default"
		}
		ch := model.Channel{Id: 170 + i, Name: "test", Type: constant.ChannelTypeOpenAI, Key: "test", Status: common.ChannelStatusEnabled, Group: group, Models: name, Priority: common.GetPointer(priority), Weight: common.GetPointer(uint(1))}
		require.NoError(t, db.Create(&ch).Error)
		require.NoError(t, ch.AddAbilities(db))
	}
	for _, cached := range []bool{false, true} {
		common.MemoryCacheEnabled = cached
		model.InitChannelCache()
		c := newPinRetryContext()
		info := &relaycommon.RelayInfo{OriginModelName: name + "@effort:low", TokenGroup: "mojuan"}
		route := newPrivateChatRoute(c, info)
		require.NotNil(t, route)
		require.True(t, route.admit(170))
		for _, want := range []int{171, 172} {
			route.finish(0)
			require.True(t, route.selectNext(c, info))
			require.Equal(t, want, route.next.Id)
		}
		route.finish(0)
		require.False(t, route.selectNext(c, info))
	}
}

func TestPrivateChatScopeAndCommittedResponse(t *testing.T) {
	c := newPinRetryContext()
	info := &relaycommon.RelayInfo{OriginModelName: "gemini-4-carbon", TokenGroup: "default"}
	require.Nil(t, newPrivateChatRoute(c, info))
	info.TokenGroup = "internal"
	info.OriginModelName = "gemini-2.5-flash-image"
	require.Nil(t, newPrivateChatRoute(c, info))
	info.OriginModelName = "gemini-3.8-flash@effort:high"
	route := newPrivateChatRoute(c, info)
	require.NotNil(t, route)
	require.Equal(t, "gemini-3.8-flash", route.model)
	c.Writer.WriteHeaderNow()
	err := types.NewOpenAIError(errors.New("failed"), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway)
	require.Equal(t, "response_started", route.failed(c, info, err, service.PolicyDecision{Action: "retry"}).Reason)
	service.GetChannelConstraints(c).AddPin(dto.ChannelPin{ChannelId: 69, Source: dto.PinSourceToken})
	require.Nil(t, newPrivateChatRoute(c, info))
}
