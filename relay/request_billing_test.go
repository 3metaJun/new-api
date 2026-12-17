package relay

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestMojuanAutoRetryRepricesBothDirections(t *testing.T) {
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(k, v string) error { saved[k] = v; return nil }))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(saved)) })
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode":   `{"test-chat":"tiered_expr"}`,
		"billing_setting.billing_expr":   `{"test-chat":"tier(\"public\", p * 2)"}`,
		billing_setting.MojuanExprOption: `{"test-chat":"tier(\"private\", p * 12)"}`,
	}))
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	reservation := &imageReservation{held: 1000, limit: 10000}
	info := &relaycommon.RelayInfo{OriginModelName: "test-chat", TokenGroup: "auto", UsingGroup: "default", Billing: reservation}
	info.SetEstimatePromptTokens(1000)
	_, err := helper.ModelPriceHelper(ctx, info, 1000, requestBillingMeta(info))
	require.NoError(t, err)
	for _, group := range []string{"mojuan", "default"} {
		ctx.Set("auto_group", group)
		require.Nil(t, RefreshSelectedPrice(ctx, info))
		require.Nil(t, service.PrepareTieredBillingForSelectedGroup(ctx, info))
		ok, quota, _ := service.TryTieredSettle(info, billingexpr.TokenParams{P: 1000})
		require.True(t, ok)
		require.Equal(t, map[string]int{"mojuan": 6000, "default": 1000}[group], quota)
		require.Same(t, reservation, info.Billing)
		require.Equal(t, 6000, reservation.held)
	}
}
