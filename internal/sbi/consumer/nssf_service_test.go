package consumer

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	amf_context "github.com/free5gc/amf/internal/context"
	"github.com/free5gc/amf/pkg/factory"
	"github.com/free5gc/openapi/models"
	Nnssf_NSSelection "github.com/free5gc/openapi/nssf/NSSel"
)

func TestRetryWithTimeout(t *testing.T) {
	errFail := errors.New("nssf not found")

	tests := []struct {
		name     string
		timeout  time.Duration
		interval time.Duration
		// failures is the number of leading calls that fail; -1 means every call fails
		failures     int
		wantErr      bool
		minCalls     int
		maxCalls     int
		wantErrInMsg string
	}{
		{
			name:     "success on first attempt",
			timeout:  50 * time.Millisecond,
			interval: 10 * time.Millisecond,
			failures: 0,
			minCalls: 1,
			maxCalls: 1,
		},
		{
			name:     "success after retries",
			timeout:  500 * time.Millisecond,
			interval: 5 * time.Millisecond,
			failures: 2,
			minCalls: 3,
			maxCalls: 3,
		},
		{
			name:         "give up after timeout and wraps last error",
			timeout:      50 * time.Millisecond,
			interval:     20 * time.Millisecond,
			failures:     -1,
			wantErr:      true,
			minCalls:     2,
			maxCalls:     4,
			wantErrInMsg: "NSSF selection timeout after 50ms",
		},
		{
			name:         "interval longer than timeout tries exactly once",
			timeout:      10 * time.Millisecond,
			interval:     time.Second,
			failures:     -1,
			wantErr:      true,
			minCalls:     1,
			maxCalls:     1,
			wantErrInMsg: "NSSF selection timeout after 10ms",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			start := time.Now()
			err := retryWithTimeout(tt.timeout, tt.interval, func() error {
				calls++
				if tt.failures < 0 || calls <= tt.failures {
					return errFail
				}
				return nil
			})

			if tt.wantErr {
				assert.ErrorIs(t, err, errFail)
				assert.ErrorContains(t, err, tt.wantErrInMsg)
			} else {
				assert.NoError(t, err)
			}
			assert.GreaterOrEqual(t, calls, tt.minCalls)
			assert.LessOrEqual(t, calls, tt.maxCalls)
			assert.Less(t, time.Since(start), time.Second)
		})
	}
}

// The product budget must allow at least one retry, otherwise a transient
// NRF hiccup would immediately reject the UE.
func TestNssfSelectionBudget(t *testing.T) {
	assert.Positive(t, nssfSelectionRetryInterval)
	assert.Greater(t, nssfSelectionTimeout, nssfSelectionRetryInterval)
}

func TestHomePlmnIdForUe(t *testing.T) {
	amfSelf := amf_context.GetSelf()
	prevGuami := amfSelf.ServedGuamiList
	prevPlmn := amfSelf.PlmnSupportList
	t.Cleanup(func() {
		amfSelf.ServedGuamiList = prevGuami
		amfSelf.PlmnSupportList = prevPlmn
	})
	amfSelf.ServedGuamiList = []models.Guami{{
		PlmnId: &models.PlmnIdNid{Mcc: "208", Mnc: "93"},
		AmfId:  "cafe00",
	}}
	amfSelf.PlmnSupportList = []factory.PlmnSupportItem{{
		PlmnId: &models.PlmnId{Mcc: "208", Mnc: "93"},
	}}

	tests := []struct {
		name string
		ue   *amf_context.AmfUe
		want models.PlmnId
	}{
		{
			name: "two-digit MNC from SUPI and served PLMN",
			ue:   &amf_context.AmfUe{Supi: "imsi-208930000000001"},
			want: models.PlmnId{Mcc: "208", Mnc: "93"},
		},
		{
			name: "three-digit MNC from SUPI when MCC uses 3-digit MNC",
			ue:   &amf_context.AmfUe{Supi: "imsi-310260123456789"},
			want: models.PlmnId{Mcc: "310", Mnc: "260"},
		},
		{
			name: "SUCI PLMN when SUPI is not yet known",
			ue:   &amf_context.AmfUe{PlmnId: models.PlmnId{Mcc: "208", Mnc: "93"}},
			want: models.PlmnId{Mcc: "208", Mnc: "93"},
		},
		{
			name: "served GUAMI when UE identity has no PLMN",
			ue:   &amf_context.AmfUe{},
			want: models.PlmnId{Mcc: "208", Mnc: "93"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := homePlmnIdForUe(tt.ue)
			require.NotNil(t, got)
			assert.Equal(t, tt.want, *got)
		})
	}
}

func TestNSSelectionGetIncludesHomePlmnId(t *testing.T) {
	amfSelf := amf_context.GetSelf()
	prevNfId := amfSelf.NfId
	prevOAuth := amfSelf.OAuth2Required
	prevGuami := amfSelf.ServedGuamiList
	t.Cleanup(func() {
		amfSelf.NfId = prevNfId
		amfSelf.OAuth2Required = prevOAuth
		amfSelf.ServedGuamiList = prevGuami
	})
	amfSelf.NfId = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	amfSelf.OAuth2Required = false
	amfSelf.ServedGuamiList = []models.Guami{{
		PlmnId: &models.PlmnIdNid{Mcc: "208", Mnc: "93"},
		AmfId:  "cafe00",
	}}

	var captured url.Values
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	})
	server := httptest.NewUnstartedServer(h2c.NewHandler(handler, &http2.Server{}))
	server.Start()
	t.Cleanup(server.Close)

	ue := &amf_context.AmfUe{
		Supi:         "imsi-208930000000001",
		NssfUri:      server.URL,
		AllowedNssai: make(map[models.AccessType][]models.Nssf_NSSel_AllowedSnssai),
		Tai: models.Tai{
			PlmnId: &models.PlmnId{Mcc: "208", Mnc: "93"},
			Tac:    "000001",
		},
		SubscribedNssai: []models.Nssf_NSSel_SubscribedSnssai{{
			SubscribedSnssai: &models.Snssai{Sst: 1, Sd: "010203"},
		}},
	}

	nssfSvc := &nssfService{
		NSSelectionClients: make(map[string]*Nnssf_NSSelection.APIClient),
	}

	problem, err := nssfSvc.NSSelectionGetForRegistration(ue, []models.Nssf_NSSel_MappingOfSnssai{{
		ServingSnssai: &models.Snssai{Sst: 1, Sd: "010203"},
	}})
	require.NoError(t, err)
	require.Nil(t, problem)
	require.NotNil(t, captured)

	var homePlmn models.PlmnId
	require.NoError(t, json.Unmarshal([]byte(captured.Get("home-plmn-id")), &homePlmn))
	assert.Equal(t, "208", homePlmn.Mcc)
	assert.Equal(t, "93", homePlmn.Mnc)
	assert.Equal(t, "AMF", captured.Get("nf-type"))

	captured = nil
	_, _, pduErr := nssfSvc.NSSelectionGetForPduSession(ue, models.Snssai{Sst: 1, Sd: "010203"})
	require.NoError(t, pduErr)
	require.NotNil(t, captured)
	require.NoError(t, json.Unmarshal([]byte(captured.Get("home-plmn-id")), &homePlmn))
	assert.Equal(t, models.PlmnId{Mcc: "208", Mnc: "93"}, homePlmn)
}
