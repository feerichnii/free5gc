package processor

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
	"github.com/free5gc/smf/pkg/factory"
)

func TestRetiredTIUsageDoesNotRequestNewQuota(t *testing.T) {
	const upfID = "upf-ti"
	retired := &smf_context.URR{URRID: 10, VolumeQuota: 42}
	active := &smf_context.URR{URRID: 8}
	sm := &smf_context.SMContext{
		RequestedUnit: 4096,
		ChargingInfo: map[uint32]*smf_context.ChargingInfo{
			10: {RatingGroup: 6, UpfId: upfID, ChargingMethod: models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING},
			8:  {RatingGroup: 5, UpfId: upfID, ChargingMethod: models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING},
		},
		UrrTable: map[string]map[uint32]*smf_context.UrrEntry{
			upfID: {
				10: {Rule: retired, State: smf_context.RULE_REMOVE},
				8:  {Rule: active, State: smf_context.RULE_CREATE, RefCount: 2},
			},
		},
		UrrReports: []smf_context.UsageReport{
			{UrrId: 10, UpfId: upfID, ReportTpye: models.Chf_ConvCharging_TriggerType_FINAL, TotalVolume: 1234},
			{UrrId: 8, UpfId: upfID, ReportTpye: models.Chf_ConvCharging_TriggerType_START_OF_SERVICE_DATA_FLOW},
		},
	}
	usages := buildMultiUnitUsageFromUsageReport(sm)
	require.Len(t, usages, 2)
	for _, usage := range usages {
		if usage.RatingGroup == 6 {
			require.Equal(t, int32(1234), usage.UsedUnitContainer[0].TotalVolume)
			require.Nil(t, usage.RequestedUnit, "final usage must be charged without requesting more credit")
		} else {
			require.NotNil(t, usage.RequestedUnit, "the live service still needs its initial quota")
			require.Equal(t, sm.RequestedUnit, usage.RequestedUnit.TotalVolume)
		}
	}
	processor := &Processor{}
	processor.updateGrantedQuota(sm, []models.Chf_ConvCharging_MultipleUnitInformation{{
		RatingGroup: 6, UPFID: upfID,
		GrantedUnit: &models.Chf_ConvCharging_GrantedUnit{TotalVolume: 9999},
		Triggers: []models.Chf_ConvCharging_Trigger{{
			TriggerType: models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED,
		}},
	}})
	require.Equal(t, uint64(42), retired.VolumeQuota)
	require.Equal(t, smf_context.RULE_REMOVE, sm.GetUrrState(upfID, retired.URRID))
	// A final report and a live report may share the same charging group.
	sm.ChargingInfo[10].RatingGroup = 5
	sm.UrrReports = []smf_context.UsageReport{
		{UrrId: 10, UpfId: upfID, ReportTpye: models.Chf_ConvCharging_TriggerType_FINAL, TotalVolume: 1234},
		{UrrId: 8, UpfId: upfID, ReportTpye: models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED},
	}
	usages = buildMultiUnitUsageFromUsageReport(sm)
	require.Len(t, usages, 1)
	require.Len(t, usages[0].UsedUnitContainer, 2)
	require.NotNil(t, usages[0].RequestedUnit, "retiring TI must not suppress the live service's credit request")
	seqs := []int32{
		usages[0].UsedUnitContainer[0].LocalSequenceNumber,
		usages[0].UsedUnitContainer[1].LocalSequenceNumber,
	}
	require.ElementsMatch(t, []int32{3, 4}, seqs)
}

func TestDeletingTIURRStopsTimersButKeepsFinalChargingIdentity(t *testing.T) {
	const upfID = "upf-ti"
	info := &smf_context.ChargingInfo{
		UpfId: upfID, RatingGroup: 6,
		ChargingMethod: models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING,
	}
	info.VolumeLimitExpiryTimer = smf_context.NewTimer(time.Hour, 1, func(int32) {}, func() {})
	info.EventLimitExpiryTimer = smf_context.NewTimer(time.Hour, 1, func(int32) {}, func() {})
	sm := &smf_context.SMContext{
		ChargingInfo: map[uint32]*smf_context.ChargingInfo{10: info},
		UrrTable: map[string]map[uint32]*smf_context.UrrEntry{
			upfID: {10: {Rule: &smf_context.URR{URRID: 10}, State: smf_context.RULE_REMOVE}},
		},
		UrrReports: []smf_context.UsageReport{{
			UrrId: 10, UpfId: upfID, ReportTpye: models.Chf_ConvCharging_TriggerType_FINAL, TotalVolume: 300,
		}},
	}
	sm.DeleteFromUrrTable(upfID, 10)
	require.Nil(t, info.VolumeLimitExpiryTimer)
	require.Nil(t, info.EventLimitExpiryTimer)
	require.Same(t, info, sm.ChargingInfo[10])
	usages := buildMultiUnitUsageFromUsageReport(sm)
	require.Len(t, usages, 1)
	require.Equal(t, int32(300), usages[0].UsedUnitContainer[0].TotalVolume)
	require.Equal(t, int32(1), usages[0].UsedUnitContainer[0].LocalSequenceNumber)
	require.Nil(t, usages[0].RequestedUnit)
	// A delayed CHF response must not recreate a quota or timer after deletion.
	(&Processor{}).updateGrantedQuota(sm, []models.Chf_ConvCharging_MultipleUnitInformation{{
		RatingGroup: 6, UPFID: upfID,
	}})
	require.Empty(t, sm.UrrTable[upfID])
}

func TestStaticAnchorsKeepSeparateChargingUPFIdentity(t *testing.T) {
	sm := &smf_context.SMContext{
		ChargingInfo: map[uint32]*smf_context.ChargingInfo{
			1: {RatingGroup: 5, UpfId: "old-anchor"},
			2: {RatingGroup: 5, UpfId: "mec-anchor"},
		},
		UrrReports: []smf_context.UsageReport{
			{UrrId: 1, UpfId: "old-anchor", ReportTpye: models.Chf_ConvCharging_TriggerType_FINAL, TotalVolume: 100},
			{UrrId: 2, UpfId: "mec-anchor", ReportTpye: models.Chf_ConvCharging_TriggerType_FINAL, TotalVolume: 200},
		},
	}
	usages := buildMultiUnitUsageFromUsageReport(sm)
	require.Len(t, usages, 2, "one rating group at two anchors must not lose its UPF identity")
	volumes := make(map[string]int32)
	for _, usage := range usages {
		require.Equal(t, int32(5), usage.RatingGroup)
		require.Len(t, usage.UsedUnitContainer, 1)
		volumes[usage.UPFID] = usage.UsedUnitContainer[0].TotalVolume
	}
	require.Equal(t, map[string]int32{"old-anchor": 100, "mec-anchor": 200}, volumes)
}

func TestInitialMultipleUnitUsageFromPccRules(t *testing.T) {
	old := factory.SmfConfig
	t.Cleanup(func() { factory.SmfConfig = old })

	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
			"GENERIC":   {PccRuleId: "GENERIC", RefChgData: []string{"ChgId-1"}},
			"SERVICE_1": {PccRuleId: "SERVICE_1", RefChgData: []string{"ChgId-2", "ChgId-1"}},
		},
		ChgDecs: map[string]*models.Pcf_SMPolCtrl_ChargingData{
			"ChgId-1": {ChgId: "ChgId-1", RatingGroup: 100, Online: true},
			"ChgId-2": {ChgId: "ChgId-2", RatingGroup: 200, Online: false},
		},
	}
	sm := &smf_context.SMContext{RequestedUnit: 1000}

	factory.SmfConfig = nil
	require.Nil(t, initialMultipleUnitUsage(sm, decision))

	factory.SmfConfig = &factory.Config{Configuration: &factory.Configuration{ChargingCreateMultipleUnitUsage: "none"}}
	require.Nil(t, initialMultipleUnitUsage(sm, decision))

	factory.SmfConfig.Configuration.ChargingCreateMultipleUnitUsage = "ratingGroup"
	usage := initialMultipleUnitUsage(sm, decision)
	require.Len(t, usage, 2)
	require.Equal(t, int32(100), usage[0].RatingGroup)
	require.Nil(t, usage[0].RequestedUnit)
	require.Equal(t, int32(200), usage[1].RatingGroup)
	require.Empty(t, usage[0].UPFID)

	factory.SmfConfig.Configuration.ChargingCreateMultipleUnitUsage = "ratingGroupQuota"
	usage = initialMultipleUnitUsage(sm, decision)
	require.NotNil(t, usage[0].RequestedUnit)
	require.Equal(t, int32(1000), usage[0].RequestedUnit.TotalVolume)
	require.Nil(t, usage[1].RequestedUnit, "offline rating group does not request quota")
}

func TestInitialMultipleUnitUsageIncludesSelectedUPFID(t *testing.T) {
	old := factory.SmfConfig
	t.Cleanup(func() { factory.SmfConfig = old })
	require.NoError(t, smf_context.InitSmfContext(&factory.Config{
		Info: &factory.Info{Version: "1.0.0", Description: "create upfid"},
		Configuration: &factory.Configuration{
			Sbi:  &factory.Sbi{RegisterIPv4: "127.0.0.1", BindingIPv4: "127.0.0.1"},
			PFCP: &factory.PFCP{ExternalAddr: "127.0.0.1", NodeID: "127.0.0.1"},
		},
	}))
	factory.SmfConfig = &factory.Config{Configuration: &factory.Configuration{
		ChargingCreateMultipleUnitUsage: "ratingGroup",
	}}
	upf := smf_context.NewUPF(&pfcptype.NodeID{
		NodeIdType: pfcptype.NodeIdTypeIpv4Address, IP: net.ParseIP("192.0.2.50").To4(),
	}, nil)
	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
			"SERVICE_1": {PccRuleId: "SERVICE_1", RefChgData: []string{"ChgId-2"}},
		},
		ChgDecs: map[string]*models.Pcf_SMPolCtrl_ChargingData{
			"ChgId-2": {ChgId: "ChgId-2", RatingGroup: 13, Online: true},
		},
	}
	usage := initialMultipleUnitUsage(&smf_context.SMContext{
		SelectedUPF: &smf_context.UPNode{UPF: upf},
	}, decision)
	require.Len(t, usage, 1)
	require.Equal(t, int32(13), usage[0].RatingGroup)
	require.Equal(t, upf.UUID(), usage[0].UPFID)
}

func TestInitialMultipleUnitUsageUsesLocalPccRuleTemplate(t *testing.T) {
	old := factory.SmfConfig
	t.Cleanup(func() { factory.SmfConfig = old })
	factory.SmfConfig = &factory.Config{Configuration: &factory.Configuration{
		ChargingCreateMultipleUnitUsage: "ratingGroupQuota",
		PccRuleTemplates: map[string]*models.Pcf_SMPolCtrl_PccRule{
			"SERVICE_1": {
				FlowInfos: []models.Pcf_SMPolCtrl_FlowInformation{{
					FlowDescription: "permit out ip from any to assigned",
				}},
				RefChgData: []string{"ChgId-1"},
			},
		},
		ChgDecs: map[string]*models.Pcf_SMPolCtrl_ChargingData{
			"ChgId-1": {ChgId: "ChgId-1", RatingGroup: 100, Online: true},
		},
	}}

	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
			"SERVICE_1": {PccRuleId: "SERVICE_1"},
		},
	}
	require.NoError(t, smf_context.SupplementPccRulesFromConfig(decision))
	usage := initialMultipleUnitUsage(&smf_context.SMContext{RequestedUnit: 1000}, decision)
	require.Len(t, usage, 1)
	require.Equal(t, int32(100), usage[0].RatingGroup)
	require.NotNil(t, usage[0].RequestedUnit)
	require.Equal(t, int32(1000), usage[0].RequestedUnit.TotalVolume)
}

func TestGrantedQuotaWithoutUPFIDAppliesToRatingGroup(t *testing.T) {
	const upfID = "anchor-upf"
	urr := &smf_context.URR{URRID: 7}
	sm := &smf_context.SMContext{
		ChargingInfo: map[uint32]*smf_context.ChargingInfo{
			7: {
				RatingGroup:    13,
				UpfId:          upfID,
				ChargingMethod: models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING,
			},
		},
		UrrTable: map[string]map[uint32]*smf_context.UrrEntry{
			upfID: {7: {Rule: urr, State: smf_context.RULE_INITIAL, RefCount: 1}},
		},
	}
	(&Processor{}).updateGrantedQuota(sm, []models.Chf_ConvCharging_MultipleUnitInformation{{
		RatingGroup:          13,
		GrantedUnit:          &models.Chf_ConvCharging_GrantedUnit{TotalVolume: 512000},
		VolumeQuotaThreshold: 256000,
		ValidityTime:         3600,
		Triggers: []models.Chf_ConvCharging_Trigger{
			{TriggerType: models.Chf_ConvCharging_TriggerType_QUOTA_THRESHOLD},
			{TriggerType: models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED},
		},
	}})
	require.Equal(t, uint64(512000), urr.VolumeQuota)
	require.Equal(t, uint64(256000), urr.VolumeThreshold)
	require.True(t, urr.ReportingTrigger.HasVOLQU())
	require.True(t, urr.ReportingTrigger.HasVOLTH())
	require.True(t, urr.ReportingTrigger.HasQUVTI())
	require.False(t, urr.QuotaValidityTime.IsZero())
	require.Equal(t, smf_context.RULE_INITIAL, sm.GetUrrState(upfID, 7))

	sm.UrrTable[upfID][7].State = smf_context.RULE_CREATE
	(&Processor{}).updateGrantedQuota(sm, []models.Chf_ConvCharging_MultipleUnitInformation{{
		RatingGroup: 13,
		GrantedUnit: &models.Chf_ConvCharging_GrantedUnit{TotalVolume: 1000},
		Triggers: []models.Chf_ConvCharging_Trigger{
			{TriggerType: models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED},
		},
	}})
	require.Equal(t, smf_context.RULE_UPDATE, sm.GetUrrState(upfID, 7))
	require.Equal(t, uint64(1000), urr.VolumeQuota)
}

func TestGrantedQuotaAppliesWhenRefCountIsZero(t *testing.T) {
	const upfID = "anchor-upf"
	urr := &smf_context.URR{URRID: 7}
	urr.ReportingTrigger.SetSTART()
	urr.ReportingTrigger.SetPERIO()
	sm := &smf_context.SMContext{
		ChargingInfo: map[uint32]*smf_context.ChargingInfo{
			7: {
				RatingGroup:    13,
				UpfId:          upfID,
				ChargingMethod: models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING,
			},
		},
		UrrTable: map[string]map[uint32]*smf_context.UrrEntry{
			// Create-time URR may be registered before PDRAppendURRs.
			upfID: {7: {Rule: urr, State: smf_context.RULE_INITIAL, RefCount: 0}},
		},
	}
	(&Processor{}).updateGrantedQuota(sm, []models.Chf_ConvCharging_MultipleUnitInformation{{
		RatingGroup: 13,
		UPFID:       upfID,
		GrantedUnit: &models.Chf_ConvCharging_GrantedUnit{TotalVolume: 64000},
		Triggers: []models.Chf_ConvCharging_Trigger{
			{TriggerType: models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED},
		},
	}})
	require.Equal(t, uint64(64000), urr.VolumeQuota)
	require.True(t, urr.ReportingTrigger.HasVOLQU())
	require.False(t, urr.ReportingTrigger.HasSTART(), "grant must clear START to avoid per-packet rematch")
	require.NotZero(t, urr.ReportingTrigger.Flags&pfcptype.RPT_TRIG_PERIO, "grant must keep PERIO")
	require.Equal(t, smf_context.RULE_INITIAL, sm.GetUrrState(upfID, 7))
}

func TestZeroVolumeStartSkipsCHFWhenQuotaGranted(t *testing.T) {
	const upfID = "upf-start"
	urr := &smf_context.URR{URRID: 7, VolumeQuota: 64000}
	urr.ReportingTrigger.SetSTART()
	urr.ReportingTrigger.SetVOLQU()
	sm := &smf_context.SMContext{
		RequestedUnit: 4096,
		ChargingInfo: map[uint32]*smf_context.ChargingInfo{
			7: {
				RatingGroup:    13,
				UpfId:          upfID,
				ChargingMethod: models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING,
			},
		},
		UrrTable: map[string]map[uint32]*smf_context.UrrEntry{
			upfID: {7: {Rule: urr, State: smf_context.RULE_CREATE, RefCount: 2}},
		},
		UrrReports: []smf_context.UsageReport{{
			UrrId: 7, UpfId: upfID,
			ReportTpye: models.Chf_ConvCharging_TriggerType_START_OF_SERVICE_DATA_FLOW,
		}},
	}
	usages := buildMultiUnitUsageFromUsageReport(sm)
	require.Empty(t, usages, "zero-volume START with existing quota must not ask CHF again")
	require.False(t, urr.ReportingTrigger.HasSTART(), "START must be cleared")
	require.Equal(t, smf_context.RULE_UPDATE, sm.GetUrrState(upfID, 7),
		"cleared START must be pushed via Update URR")
}

func TestEnsureChargingUrrThenApplyCreateGrant(t *testing.T) {
	require.NoError(t, smf_context.InitSmfContext(&factory.Config{
		Info: &factory.Info{Version: "1.0.0", Description: "ensure create urr"},
		Configuration: &factory.Configuration{
			Sbi:  &factory.Sbi{RegisterIPv4: "127.0.0.1", BindingIPv4: "127.0.0.1"},
			PFCP: &factory.PFCP{ExternalAddr: "127.0.0.1", NodeID: "127.0.0.1"},
		},
	}))
	upf := smf_context.NewUPF(&pfcptype.NodeID{
		NodeIdType: pfcptype.NodeIdTypeIpv4Address, IP: net.ParseIP("192.0.2.51").To4(),
	}, nil)
	upf.EstablishAssociation(context.Background())
	t.Cleanup(upf.CancelAssociation)

	sm := smf_context.NewSMContext("imsi-208930000000151", 1)
	t.Cleanup(func() { smf_context.RemoveSMContext(sm.Ref) })
	sm.SelectedUPF = &smf_context.UPNode{UPF: upf}
	node := smf_context.NewDataPathNode()
	node.UPF = upf
	node.UpLinkTunnel.PDR = &smf_context.PDR{PDRID: 1}
	node.DownLinkTunnel.PDR = &smf_context.PDR{PDRID: 2}
	path := &smf_context.DataPath{Activated: true, IsDefaultPath: true, FirstDPNode: node}
	sm.Tunnel.DataPathPool[1] = path

	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		ChgDecs: map[string]*models.Pcf_SMPolCtrl_ChargingData{
			"ChgId-2": {ChgId: "ChgId-2", RatingGroup: 13, Online: true},
		},
	}
	sm.PendingChargingGrant = []models.Chf_ConvCharging_MultipleUnitInformation{{
		RatingGroup: 13,
		UPFID:       upf.UUID(),
		GrantedUnit: &models.Chf_ConvCharging_GrantedUnit{TotalVolume: 128000},
		Triggers: []models.Chf_ConvCharging_Trigger{
			{TriggerType: models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED},
		},
	}}

	processor := &Processor{}
	processor.ensureChargingUrrsForPendingGrant(sm, decision)
	require.NotEmpty(t, getUrrsByRg(sm, upf.UUID(), 13))

	processor.updateGrantedQuota(sm, sm.PendingChargingGrant)
	urrs := getUrrsByRg(sm, upf.UUID(), 13)
	require.Len(t, urrs, 1)
	require.Equal(t, uint64(128000), urrs[0].VolumeQuota)
	require.True(t, urrs[0].ReportingTrigger.HasVOLQU())
	require.Equal(t, smf_context.RULE_INITIAL, sm.GetUrrState(upf.UUID(), urrs[0].URRID))
}
