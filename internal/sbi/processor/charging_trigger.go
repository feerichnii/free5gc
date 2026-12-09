package processor

import (
	"sort"
	"time"

	"github.com/wmnsk/go-pfcp/ie"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
	"github.com/free5gc/smf/pkg/factory"
)

func (p *Processor) CreateChargingSession(smContext *smf_context.SMContext, decision *models.Pcf_SMPolCtrl_SmPolicyDecision) {
	// Templates fill refChgData and chgDecs before this request is built. Create runs
	// before ApplyPccRules, and a third-party PCF often sends only the pccRuleId.
	if decision != nil {
		if err := smf_context.SupplementPccRulesFromConfig(decision); err != nil {
			logger.ChargingLog.Warnf("PCC rule template for charging create: %+v", err)
		}
	}
	rsp, problemDetails, err := p.Consumer().SendConvergedChargingRequest(smContext, smf_context.CHARGING_INIT,
		initialMultipleUnitUsage(smContext, decision))
	if rsp != nil {
		smContext.PendingChargingGrant = rsp.MultipleUnitInformation
	}
	if problemDetails != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Init] Failed Problem[%+v]", problemDetails)
	} else if err != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Init] Error[%+v]", err)
	} else {
		logger.ChargingLog.Infof("Send Charging Data Request[Init] successfully")
	}
}

// initialMultipleUnitUsage builds the Charging Data Create multipleUnitUsage.
// none keeps the historical request with no multipleUnitUsage. ratingGroup lists
// each rating group referenced by the PCC rules after local templates are applied.
// ratingGroupQuota also asks for quota on online charging data.
func initialMultipleUnitUsage(
	smContext *smf_context.SMContext, decision *models.Pcf_SMPolCtrl_SmPolicyDecision,
) []models.Chf_ConvCharging_MultipleUnitUsage {
	mode := ""
	if factory.SmfConfig != nil && factory.SmfConfig.Configuration != nil {
		mode = factory.SmfConfig.Configuration.ChargingCreateMultipleUnitUsage
	}
	if mode == "" || mode == "none" || decision == nil {
		return nil
	}

	withQuota := mode == "ratingGroupQuota"
	seen := map[int32]struct{}{}
	var usage []models.Chf_ConvCharging_MultipleUnitUsage
	for _, rule := range decision.PccRules {
		if rule == nil {
			continue
		}
		for _, chgID := range rule.RefChgData {
			chg := decision.ChgDecs[chgID]
			if chg == nil || chg.RatingGroup == 0 {
				continue
			}
			if _, ok := seen[chg.RatingGroup]; ok {
				continue
			}
			seen[chg.RatingGroup] = struct{}{}
			item := models.Chf_ConvCharging_MultipleUnitUsage{RatingGroup: chg.RatingGroup}
			// SelectedUPF is already chosen before Charging Data Create. Send its
			// UUID so a CHF that echoes uPFID lets SMF apply the grant precisely.
			if smContext != nil && smContext.SelectedUPF != nil && smContext.SelectedUPF.UPF != nil {
				item.UPFID = smContext.SelectedUPF.UPF.UUID()
			}
			if withQuota && chg.Online && smContext != nil && smContext.RequestedUnit > 0 {
				item.RequestedUnit = &models.Chf_ConvCharging_RequestedUnit{
					TotalVolume:    smContext.RequestedUnit,
					UplinkVolume:   smContext.RequestedUnit,
					DownlinkVolume: smContext.RequestedUnit,
				}
			}
			usage = append(usage, item)
		}
	}
	sort.Slice(usage, func(i, j int) bool { return usage[i].RatingGroup < usage[j].RatingGroup })
	return usage
}

func (p *Processor) UpdateChargingSession(
	smContext *smf_context.SMContext, urrList []*smf_context.URR, trigger models.Chf_ConvCharging_Trigger,
) {
	var multipleUnitUsage []models.Chf_ConvCharging_MultipleUnitUsage

	for _, urr := range urrList {
		if chgInfo := smContext.ChargingInfo[urr.URRID]; chgInfo != nil {
			rg := chgInfo.RatingGroup
			logger.PduSessLog.Tracef("Receive Usage Report from URR[%d], correspopnding Rating Group[%d], ChargingMethod %v",
				urr.URRID, rg, chgInfo.ChargingMethod)
			triggerTime := time.Now()

			uu := models.Chf_ConvCharging_UsedUnitContainer{
				QuotaManagementIndicator: chgInfo.ChargingMethod,
				Triggers:                 []models.Chf_ConvCharging_Trigger{trigger},
				TriggerTimestamp:         &triggerTime,
				LocalSequenceNumber:      smContext.NextLocalSequenceNumber(),
			}

			muu := models.Chf_ConvCharging_MultipleUnitUsage{
				RatingGroup:       rg,
				UPFID:             chgInfo.UpfId,
				UsedUnitContainer: []models.Chf_ConvCharging_UsedUnitContainer{uu},
			}

			multipleUnitUsage = append(multipleUnitUsage, muu)
		}
	}

	_, problemDetails, err := p.Consumer().SendConvergedChargingRequest(smContext,
		smf_context.CHARGING_UPDATE, multipleUnitUsage)
	if problemDetails != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Init] Failed Problem[%+v]", problemDetails)
	} else if err != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Init] Error[%+v]", err)
	} else {
		logger.ChargingLog.Infof("Send Charging Data Request[Init] successfully")
	}
}

func (p *Processor) ReleaseChargingSession(smContext *smf_context.SMContext) {
	if !smContext.BeginChargingRelease() {
		logger.ChargingLog.Debugf("Charging Data Request[Termination] already started for SMContext[%s]", smContext.Ref)
		return
	}
	multipleUnitUsage := buildMultiUnitUsageFromUsageReport(smContext)

	_, problemDetails, err := p.Consumer().SendConvergedChargingRequest(smContext,
		smf_context.CHARGING_RELEASE, multipleUnitUsage)
	if problemDetails != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Termination] Failed Problem[%+v]", problemDetails)
	} else if err != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Termination] Error[%+v]", err)
	} else {
		logger.ChargingLog.Infof("Send Charging Data Request[Termination] successfully")
	}
}

// Report usage report to the CHF and update the URR with the charging information in the charging response
func (p *Processor) ReportUsageAndUpdateQuota(smContext *smf_context.SMContext) {
	multipleUnitUsage := buildMultiUnitUsageFromUsageReport(smContext)

	if len(multipleUnitUsage) == 0 {
		logger.ChargingLog.Infof("No report need to be charged")
		// Still push local URR updates (e.g. clear START after a zero-volume report).
		p.pushPendingUrrUpdates(smContext)
		return
	}

	rsp, problemDetails, errSendConvergedChargingRequest := p.Consumer().SendConvergedChargingRequest(smContext,
		smf_context.CHARGING_UPDATE, multipleUnitUsage)

	if problemDetails != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Update] Failed Problem[%+v]", problemDetails)
	} else if errSendConvergedChargingRequest != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Update] Error[%+v]", errSendConvergedChargingRequest)
	} else {
		logger.ChargingLog.Infof("Send Charging Data Request[Update] successfully")
		smContext.SetState(smf_context.PFCPModification)

		p.updateGrantedQuota(smContext, rsp.MultipleUnitInformation)
		p.pushPendingUrrUpdates(smContext)
	}
}

func (p *Processor) pushPendingUrrUpdates(smContext *smf_context.SMContext) {
	upfUrrMap := make(map[string][]*smf_context.URR)
	for upfId, entries := range smContext.UrrTable {
		for _, entry := range entries {
			if entry.State == smf_context.RULE_UPDATE {
				upfUrrMap[upfId] = append(upfUrrMap[upfId], entry.Rule)
			}
		}
	}
	if len(upfUrrMap) == 0 {
		logger.ChargingLog.Infof("Do not have urr that need to update charging information")
		return
	}

	smContext.SetState(smf_context.PFCPModification)
	for upfId, urrList := range upfUrrMap {
		logger.ChargingLog.Debugf("Sending PFCP Session Modification to UpfId=%s with %d URRs", upfId, len(urrList))
		for _, urr := range urrList {
			logger.ChargingLog.Debugf("URR[%d]: VolumeQuota=%d, Trigger.Volqu=%v Trigger.Start=%v",
				urr.URRID, urr.VolumeQuota, urr.ReportingTrigger.HasVOLQU(), urr.ReportingTrigger.HasSTART())
		}

		upf := smf_context.GetUpfById(upfId)
		if upf == nil {
			logger.PduSessLog.Warnf("Cound not find upf %s", upfId)
			continue
		}
		response, requestErr := p.sendSessionModificationRequest(smContext, &PFCPState{
			upf: upf, urrList: urrList,
		})
		pfcpResponseStatus := smf_context.SessionUpdateSuccess
		if requestErr != nil {
			logger.PduSessLog.Warnf("Sending PFCP Session Modification Request to AN UPF error: %+v", requestErr)
			pfcpResponseStatus = smf_context.SessionUpdateFailed
		} else {
			cause, causeErr := response.Cause.Cause()
			if causeErr != nil || cause != ie.CauseRequestAccepted {
				logger.PduSessLog.Warnf(
					"Received PFCP Session Modification Not Accepted Response from AN UPF: cause=%d err=%v",
					cause, causeErr,
				)
				pfcpResponseStatus = smf_context.SessionUpdateFailed
			} else {
				logger.PduSessLog.Infoln("Received PFCP Session Modification Accepted Response")
			}
		}
		switch pfcpResponseStatus {
		case smf_context.SessionUpdateSuccess, smf_context.SessionUpdateFailed:
			smContext.SetState(smf_context.Active)
		}
	}
}

func buildMultiUnitUsageFromUsageReport(
	smContext *smf_context.SMContext,
) []models.Chf_ConvCharging_MultipleUnitUsage {
	logger.ChargingLog.Infof("build MultiUnitUsageFromUsageReport")

	type usageKey struct {
		ratingGroup int32
		upfID       string
	}
	var ratingGroupUnitUsagesMap map[usageKey]models.Chf_ConvCharging_MultipleUnitUsage
	var multipleUnitUsage []models.Chf_ConvCharging_MultipleUnitUsage

	ratingGroupUnitUsagesMap = make(map[usageKey]models.Chf_ConvCharging_MultipleUnitUsage)
	for _, ur := range smContext.UrrReports {
		logger.ChargingLog.Debugf("Processing Usage Report: URR ID=%d, ReportType=%s", ur.UrrId, ur.ReportTpye)
		if ur.ReportTpye != "" {
			var triggers []models.Chf_ConvCharging_Trigger

			chgInfo := smContext.ChargingInfo[ur.UrrId]
			if ur.ReportTpye == models.Chf_ConvCharging_TriggerType_START_OF_SERVICE_DATA_FLOW {
				// Clear START so the next Update/Create URR does not re-arm
				// per-packet start-of-traffic reports on the UPF.
				disarmStartTrigger(smContext, ur.UpfId, ur.UrrId)
				if ur.TotalVolume == 0 && ur.UplinkVolume == 0 && ur.DownlinkVolume == 0 {
					upfForQuota := ur.UpfId
					if chgInfo != nil && chgInfo.UpfId != "" {
						upfForQuota = chgInfo.UpfId
					}
					if urr := smContext.GetUrrRule(upfForQuota, ur.UrrId); urr != nil && urr.VolumeQuota > 0 {
						logger.ChargingLog.Debugf(
							"Skip zero-volume START for URR[%d]; quota already granted", ur.UrrId)
						continue
					}
				}
			}
			if chgInfo == nil {
				var urrRule *smf_context.URR
				if ur.UpfId != "" {
					if entries, ok := smContext.UrrTable[ur.UpfId]; ok {
						if entry := entries[ur.UrrId]; entry != nil {
							urrRule = entry.Rule
						}
					}
				}
				if urrRule == nil {
					for _, entries := range smContext.UrrTable {
						if entry := entries[ur.UrrId]; entry != nil {
							urrRule = entry.Rule
							break
						}
					}
				}

				if urrRule == nil {
					logger.PduSessLog.Errorf("URR[%d] rule not found", ur.UrrId)
				} else if smf_context.IsChargingRelatedUrr(urrRule) {
					logger.PduSessLog.Errorf("Charging-related URR[%d] missing ChargingInfo", ur.UrrId)
				} else {
					logger.PduSessLog.Tracef("Skip non-charging URR[%d] with no ChargingInfo", ur.UrrId)
				}
				continue
			}

			if ur.UpfId != "" && chgInfo.UpfId != "" && ur.UpfId != chgInfo.UpfId {
				logger.ChargingLog.Warnf("Usage report UPF mismatch for URR[%d] RG[%d]: "+
					"report.UpfId=%s chargingInfo.UpfId=%s reportType=%s",
					ur.UrrId, chgInfo.RatingGroup, ur.UpfId, chgInfo.UpfId, ur.ReportTpye)
			}

			if chgInfo.ChargingLevel == smf_context.FlowCharging &&
				ur.ReportTpye == models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT {
				triggers = []models.Chf_ConvCharging_Trigger{
					{
						TriggerType:     ur.ReportTpye,
						TriggerCategory: models.Chf_ConvCharging_TriggerCategory_DEFERRED_REPORT,
					},
				}
			} else {
				triggers = []models.Chf_ConvCharging_Trigger{
					{
						TriggerType:     ur.ReportTpye,
						TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
					},
				}
			}

			rg := chgInfo.RatingGroup
			logger.ChargingLog.Debugf("Receive Usage Report from URR[%d], Rating Group[%d], ReportUpfId=%s, "+
				"ChargingInfoUpfId=%s, ChargingMethod=%v",
				ur.UrrId, rg, ur.UpfId, chgInfo.UpfId, chgInfo.ChargingMethod)
			triggerTime := time.Now()

			uu := models.Chf_ConvCharging_UsedUnitContainer{
				QuotaManagementIndicator: chgInfo.ChargingMethod,
				Triggers:                 triggers,
				TriggerTimestamp:         &triggerTime,
				DownlinkVolume:           int32(ur.DownlinkVolume),
				UplinkVolume:             int32(ur.UplinkVolume),
				TotalVolume:              int32(ur.TotalVolume),
				LocalSequenceNumber:      smContext.NextLocalSequenceNumber(),
			}
			upfID := ur.UpfId
			if upfID == "" {
				upfID = chgInfo.UpfId
			}
			key := usageKey{ratingGroup: rg, upfID: upfID}
			unitUsage, exists := ratingGroupUnitUsagesMap[key]
			if !exists {
				unitUsage.RatingGroup, unitUsage.UPFID = rg, upfID
			}
			unitUsage.UsedUnitContainer = append(unitUsage.UsedUnitContainer, uu)
			// Preserve final usage, but request credit only for a live service.
			// A later live report can share a group with an earlier final report.
			if chgInfo.ChargingMethod == models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING &&
				ur.ReportTpye != models.Chf_ConvCharging_TriggerType_FINAL &&
				len(getLiveUrrsByRg(smContext, upfID, rg)) != 0 {
				unitUsage.RequestedUnit = &models.Chf_ConvCharging_RequestedUnit{
					TotalVolume: smContext.RequestedUnit, DownlinkVolume: smContext.RequestedUnit,
					UplinkVolume: smContext.RequestedUnit,
				}
			}
			ratingGroupUnitUsagesMap[key] = unitUsage
		} else {
			logger.PduSessLog.Tracef("Report for urr (%d) will not be charged", ur.UrrId)
		}
	}

	smContext.UrrReports = []smf_context.UsageReport{}

	for _, unitUsage := range ratingGroupUnitUsagesMap {
		multipleUnitUsage = append(multipleUnitUsage, unitUsage)
	}

	return multipleUnitUsage
}

// getLiveUrrsByRg returns charging URRs that are still attached to at least one PDR.
// Used when deciding whether to request more credit for a live service.
func getLiveUrrsByRg(smContext *smf_context.SMContext, upfId string, rg int32) []*smf_context.URR {
	return collectUrrsByRg(smContext, upfId, rg, true)
}

// getUrrsByRg returns charging URRs for a rating group so granted quota can be
// installed. RefCount may still be 0 for a RULE_INITIAL URR created before PDR
// attach, so quota application does not require a live PDR reference.
func getUrrsByRg(smContext *smf_context.SMContext, upfId string, rg int32) []*smf_context.URR {
	return collectUrrsByRg(smContext, upfId, rg, false)
}

func collectUrrsByRg(
	smContext *smf_context.SMContext, upfId string, rg int32, requireRef bool,
) []*smf_context.URR {
	var foundUrrs []*smf_context.URR
	collect := func(entries map[uint32]*smf_context.UrrEntry, searchUpf string) {
		for urrID, entry := range entries {
			if entry == nil || entry.Rule == nil || entry.State == smf_context.RULE_REMOVE {
				continue
			}
			if requireRef && entry.RefCount <= 0 {
				continue
			}
			info := smContext.ChargingInfo[urrID]
			if info == nil || info.RatingGroup != rg {
				continue
			}
			foundUrrs = append(foundUrrs, entry.Rule)
			logger.ChargingLog.Debugf("Found URR[%d] for RatingGroup[%d], UpfId=%s", urrID, rg, searchUpf)
		}
	}

	if upfId != "" {
		collect(smContext.UrrTable[upfId], upfId)
	} else {
		// CHF omitted uPFID (or Create had none to echo): match by rating group.
		for id, entries := range smContext.UrrTable {
			logger.ChargingLog.Debugf("CHF omitted UPFID, searching RatingGroup[%d] on UPF %s", rg, id)
			collect(entries, id)
		}
	}

	if len(foundUrrs) > 1 {
		logger.ChargingLog.Debugf("Multiple URRs (%d) found for RatingGroup[%d], UpfId=%s - Will update ALL of them",
			len(foundUrrs), rg, upfId)
	}

	return foundUrrs
}

// ensureChargingUrrsForPendingGrant creates online/offline charging URRs for
// rating groups granted on Charging Data Create when ApplyPccRules did not
// install them yet (or failed after Create already received grantedUnit).
func (p *Processor) ensureChargingUrrsForPendingGrant(
	smContext *smf_context.SMContext, decision *models.Pcf_SMPolCtrl_SmPolicyDecision,
) {
	if smContext == nil || len(smContext.PendingChargingGrant) == 0 {
		return
	}
	if decision != nil {
		if err := smf_context.SupplementPccRulesFromConfig(decision); err != nil {
			logger.ChargingLog.Warnf("PCC rule template while ensuring create quota URRs: %+v", err)
		}
	}

	path := chargingDataPath(smContext)
	if path == nil {
		logger.ChargingLog.Warnf("No activated data path to install charging URRs for pending CHF grant")
		return
	}

	for _, ui := range smContext.PendingChargingGrant {
		upfId := ui.UPFID
		if len(getUrrsByRg(smContext, upfId, ui.RatingGroup)) > 0 {
			continue
		}
		chgData := chargingDataForRatingGroup(smContext, decision, ui.RatingGroup)
		if chgData == nil {
			logger.ChargingLog.Warnf(
				"No charging data for RatingGroup[%d] while ensuring URR for pending CHF grant", ui.RatingGroup)
			continue
		}
		level := smf_context.PduSessionCharging
		for _, rule := range smContext.PCCRules {
			if rule == nil || rule.RefChgDataID() == "" {
				continue
			}
			data := smContext.ChargingData[rule.RefChgDataID()]
			if data == nil && decision != nil {
				data = decision.ChgDecs[rule.RefChgDataID()]
			}
			if data == nil || data.RatingGroup != ui.RatingGroup {
				continue
			}
			if chgLevel, err := rule.IdentifyChargingLevel(); err == nil {
				level = chgLevel
			}
			break
		}
		logger.ChargingLog.Infof(
			"Creating charging URR for pending CHF grant RatingGroup[%d] on data path", ui.RatingGroup)
		path.AddChargingRules(smContext, level, chgData, nil)
	}
}

func chargingDataPath(smContext *smf_context.SMContext) *smf_context.DataPath {
	if smContext == nil || smContext.Tunnel == nil {
		return nil
	}
	if path := smContext.Tunnel.DataPathPool.GetDefaultPath(); path != nil && path.Activated {
		return path
	}
	for _, path := range smContext.Tunnel.DataPathPool {
		if path != nil && path.Activated {
			return path
		}
	}
	return nil
}

func chargingDataForRatingGroup(
	smContext *smf_context.SMContext, decision *models.Pcf_SMPolCtrl_SmPolicyDecision, rg int32,
) *models.Pcf_SMPolCtrl_ChargingData {
	match := func(data *models.Pcf_SMPolCtrl_ChargingData) bool {
		return data != nil && data.RatingGroup == rg && (data.Online || data.Offline)
	}
	if smContext != nil {
		for _, data := range smContext.ChargingData {
			if match(data) {
				return data
			}
		}
	}
	if decision != nil {
		for _, data := range decision.ChgDecs {
			if match(data) {
				return data
			}
		}
	}
	if factory.SmfConfig != nil && factory.SmfConfig.Configuration != nil {
		for _, data := range factory.SmfConfig.Configuration.ChgDecs {
			if match(data) {
				return data
			}
		}
	}
	return nil
}

// Update the urr by the charging information renewed by chf
func (p *Processor) updateGrantedQuota(
	smContext *smf_context.SMContext, multipleUnitInformation []models.Chf_ConvCharging_MultipleUnitInformation,
) {
	logger.ChargingLog.Debugf("updateGrantedQuota: Received %d MultipleUnitInformation from CHF",
		len(multipleUnitInformation))

	for _, ui := range multipleUnitInformation {
		rg := ui.RatingGroup
		upfId := ui.UPFID
		logger.ChargingLog.Debugf("Processing CHF response: RatingGroup=%d, UpfId=%s", rg, upfId)

		urrs := getUrrsByRg(smContext, upfId, rg)
		if len(urrs) == 0 {
			// Only treat the grant as retired when every charging identity for
			// this rating group (and UPF, when provided) has left UrrTable.
			retired := false
			for urrID, info := range smContext.ChargingInfo {
				if info == nil || info.RatingGroup != rg {
					continue
				}
				if upfId != "" && info.UpfId != "" && info.UpfId != upfId {
					continue
				}
				stillPresent := false
				for id, entries := range smContext.UrrTable {
					if upfId != "" && id != upfId {
						continue
					}
					if entry := entries[urrID]; entry != nil && entry.State != smf_context.RULE_REMOVE {
						stillPresent = true
						break
					}
				}
				if !stillPresent {
					retired = true
					break
				}
			}
			if retired {
				logger.ChargingLog.Debugf("Ignore quota for retired RatingGroup[%d], UpfId=%s", rg, upfId)
				continue
			}
			logger.ChargingLog.Errorf("Cannot find URR for RatingGroup[%d], UpfId=%s - Quota will NOT be updated", rg, upfId)
			continue
		}

		// Update ALL URRs with the same Rating Group
		for _, urr := range urrs {
			logger.ChargingLog.Debugf("Will update URR[%d] with quota from RatingGroup[%d]", urr.URRID, rg)
			// Keep PERIO/VOLTH already configured on the charging URR, but always
			// clear START: re-provisioning START after a grant re-arms per-packet
			// start-of-traffic reports on some UPFs.
			trigger := urr.ReportingTrigger
			trigger.Flags &^= pfcptype.RPT_TRIG_START
			realUpf := upfId
			if chgInfo := smContext.ChargingInfo[urr.URRID]; chgInfo != nil && chgInfo.UpfId != "" {
				realUpf = chgInfo.UpfId
			}
			// A URR that has not been installed yet must stay INITIAL so PFCP
			// Session Establishment carries the granted quota.
			if smContext.GetUrrState(realUpf, urr.URRID) != smf_context.RULE_INITIAL {
				smContext.SetUrrState(realUpf, urr.URRID, smf_context.RULE_UPDATE)
			}
			chgInfo := smContext.ChargingInfo[urr.URRID]

			for _, t := range ui.Triggers {
				switch t.TriggerType {
				case models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT:
					// According to 32.255, the for the trigger "Expirt of datavolume limit" have two reporting level
					// In the Pdu sesion level, the report should be "Immediate report",
					// that is this report should send to CHF immediately
					// In the Rating Group level, the report should be "Defferd report", that is this report should send to CHF
					// when the in the next charging request triggereed
					// by charging trigger that belongs to the type of immediate report

					// TODO: Currently CHF cannot identify the report level since it only knows the rating group,
					// so the both charging level of "Expirt of datavolume limit"
					// will be included in the report, and the report type will be determined by the SMF
					switch chgInfo.ChargingLevel {
					case smf_context.PduSessionCharging:
						if t.TriggerCategory == models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT {
							smContext.Log.Infof("Add Volume Limit Expiry Timer for Pdu session, it's rating group is [%d]", rg)

							if chgInfo.VolumeLimitExpiryTimer != nil {
								chgInfo.VolumeLimitExpiryTimer.Stop()
								chgInfo.VolumeLimitExpiryTimer = nil
							}

							chgInfo.VolumeLimitExpiryTimer = smf_context.NewTimer(time.Duration(t.VolumeLimit)*time.Second, 1,
								func(expireTimes int32) {
									smContext.SMLock.Lock()
									defer smContext.SMLock.Unlock()
									entry := smContext.UrrTable[ui.UPFID][urr.URRID]
									if entry == nil || entry.RefCount == 0 || entry.State == smf_context.RULE_REMOVE {
										return
									}
									urrList := []*smf_context.URR{urr}
									upf := smf_context.GetUpfById(ui.UPFID)
									if upf != nil {
										p.QueryReport(smContext, upf, urrList, models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT)
										p.ReportUsageAndUpdateQuota(smContext)
									}
								},
								func() {
									smContext.Log.Tracef("Volume Limit Expiry for Pdu session, it's rating group is [%d]", rg)
									chgInfo.VolumeLimitExpiryTimer.Stop()
									chgInfo.VolumeLimitExpiryTimer = nil
								})
						}
					case smf_context.FlowCharging:
						if t.TriggerCategory == models.Chf_ConvCharging_TriggerCategory_DEFERRED_REPORT {
							smContext.Log.Infof("Add Volume Limit Expiry Timer for rating group [%d] ", rg)

							if chgInfo.VolumeLimitExpiryTimer != nil {
								chgInfo.VolumeLimitExpiryTimer.Stop()
								chgInfo.VolumeLimitExpiryTimer = nil
							}

							chgInfo.VolumeLimitExpiryTimer = smf_context.NewTimer(time.Duration(t.VolumeLimit)*time.Second, 1,
								func(expireTimes int32) {
									smContext.SMLock.Lock()
									defer smContext.SMLock.Unlock()
									entry := smContext.UrrTable[ui.UPFID][urr.URRID]
									if entry == nil || entry.RefCount == 0 || entry.State == smf_context.RULE_REMOVE {
										return
									}
									urrList := []*smf_context.URR{urr}
									upf := smf_context.GetUpfById(ui.UPFID)
									if upf != nil {
										p.QueryReport(smContext, upf, urrList, models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT)
									}
								},
								func() {
									smContext.Log.Tracef("Volume Limit Expiry for rating group [%d]", rg)
									chgInfo.VolumeLimitExpiryTimer.Stop()
									chgInfo.VolumeLimitExpiryTimer = nil
								})
						}
					}
				case models.Chf_ConvCharging_TriggerType_MAX_NUMBER_OF_CHANGES_IN_CHARGING_CONDITIONS:
					switch chgInfo.ChargingLevel {
					case smf_context.PduSessionCharging:
						chgInfo.EventLimitExpiryTimer = smf_context.NewTimer(time.Duration(t.EventLimit)*time.Second, 1,
							func(expireTimes int32) {
								smContext.SMLock.Lock()
								defer smContext.SMLock.Unlock()
								entry := smContext.UrrTable[ui.UPFID][urr.URRID]
								if entry == nil || entry.RefCount == 0 || entry.State == smf_context.RULE_REMOVE {
									return
								}
								urrList := []*smf_context.URR{urr}
								upf := smf_context.GetUpfById(ui.UPFID)
								if upf != nil {
									p.QueryReport(smContext, upf, urrList, models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT)
									p.ReportUsageAndUpdateQuota(smContext)
								}
							},
							func() {
								smContext.Log.Tracef("Event Limit Expiry Timer is triggered")
								chgInfo.EventLimitExpiryTimer = nil
							})
					default:
						smContext.Log.Tracef("MAX_NUMBER_OF_CHANGES_IN_CHARGING_CONDITIONS" +
							"should only be applied to PDU session level charging")
					}
				case models.Chf_ConvCharging_TriggerType_QUOTA_THRESHOLD:
					if ui.VolumeQuotaThreshold != 0 {
						trigger.SetVOLTH()
						urr.VolumeThreshold = uint64(ui.VolumeQuotaThreshold)
					}
				// The difference between the quota validity time and the volume limit is
				// that the validity time is counted by the UPF, the volume limit is counted by the SMF
				case models.Chf_ConvCharging_TriggerType_VALIDITY_TIME:
					if ui.ValidityTime != 0 {
						trigger.SetQUVTI()
						urr.QuotaValidityTime = time.Now().Add(time.Second * time.Duration(ui.ValidityTime))
					}
				case models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED:
					if chgInfo.ChargingMethod == models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING {
						if ui.GrantedUnit != nil {
							trigger.SetVOLQU()
							urr.VolumeQuota = uint64(ui.GrantedUnit.TotalVolume)
							logger.ChargingLog.Debugf("QUOTA_EXHAUSTED: Setting VolumeQuota=%d", urr.VolumeQuota)
						} else {
							// No granted quota, so set the urr.VolumeQuota to 0, upf should stop send traffic
							logger.ChargingLog.Warnf("No granted quota, setting VolumeQuota=0")
							trigger.SetVOLQU()
							urr.VolumeQuota = 0
						}
					}
				}
			}

			if ui.ValidityTime != 0 && urr.QuotaValidityTime.IsZero() {
				trigger.SetQUVTI()
				urr.QuotaValidityTime = time.Now().Add(time.Second * time.Duration(ui.ValidityTime))
			}
			urr.ReportingTrigger = trigger
		} // end for each urr
	}
}

// disarmStartTrigger clears the START reporting trigger on a charging URR and
// marks it for PFCP update when the URR is already installed. Some UPFs treat
// Update URR with START as a re-arm of "start of traffic" and report again for
// every subsequent packet that matches the SDF.
func disarmStartTrigger(smContext *smf_context.SMContext, upfId string, urrId uint32) {
	try := func(id string) bool {
		if id == "" {
			return false
		}
		urr := smContext.GetUrrRule(id, urrId)
		if urr == nil || !urr.ReportingTrigger.HasSTART() {
			return false
		}
		urr.ReportingTrigger.Flags &^= pfcptype.RPT_TRIG_START
		if smContext.GetUrrState(id, urrId) != smf_context.RULE_INITIAL {
			smContext.SetUrrState(id, urrId, smf_context.RULE_UPDATE)
		}
		logger.ChargingLog.Debugf("Cleared START trigger on URR[%d] UpfId=%s", urrId, id)
		return true
	}
	if try(upfId) {
		return
	}
	if chg := smContext.ChargingInfo[urrId]; chg != nil && try(chg.UpfId) {
		return
	}
	for id := range smContext.UrrTable {
		if try(id) {
			return
		}
	}
}
