package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/voiceassets"
	"github.com/gin-gonic/gin"
)

func (h *AdminAPIKeyHandler) SetVoiceInventoryManager(manager voiceassets.InventoryManager) {
	h.voiceInventory = manager
}

// inventoryFilter reads a slot list's paging and filters; a bad value is refused
// rather than ignored so a typo cannot silently widen a list.
func inventoryFilter(c *gin.Context) (voiceassets.InventoryFilter, bool) {
	f := voiceassets.InventoryFilter{Assignment: c.Query("assignment"), State: c.Query("state"), Limit: 100}
	for key, target := range map[string]*int{"limit": &f.Limit, "offset": &f.Offset} {
		if raw := c.Query(key); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil {
				voiceSlotError(c, voiceassets.ErrSlotRequest)
				return f, false
			}
			*target = value
		}
	}
	if f.Validate() != nil {
		voiceSlotError(c, voiceassets.ErrSlotRequest)
		return f, false
	}
	return f, true
}

// VoiceCloneSlotInventory lists every slot in the platform with its organization.
func (h *AdminAPIKeyHandler) VoiceCloneSlotInventory(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if h.voiceInventory == nil {
		voiceSlotError(c, mediatasks.ErrUnavailable)
		return
	}
	f, ok := inventoryFilter(c)
	if !ok {
		return
	}
	value, err := h.voiceInventory.SlotInventory(c.Request.Context(), f)
	if err != nil {
		voiceSlotError(c, err)
		return
	}
	response.Success(c, value)
}

// OrganizationVoiceCloneSlotItems lists the slots reserved for one organization.
func (h *AdminAPIKeyHandler) OrganizationVoiceCloneSlotItems(c *gin.Context) {
	user, ok := h.voiceSlotOrganization(c)
	if !ok {
		return
	}
	if h.voiceInventory == nil {
		voiceSlotError(c, mediatasks.ErrUnavailable)
		return
	}
	f, ok := inventoryFilter(c)
	if !ok {
		return
	}
	f.UserID, f.Assignment = user.ID, ""
	value, err := h.voiceInventory.OrganizationSlotItems(c.Request.Context(), f)
	if err != nil {
		voiceSlotError(c, err)
		return
	}
	response.Success(c, value)
}

// ImportVoiceCloneSlots adds prepaid speakers to the inventory, unassigned.
func (h *AdminAPIKeyHandler) ImportVoiceCloneSlots(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if h.voiceInventory == nil {
		voiceSlotError(c, mediatasks.ErrUnavailable)
		return
	}
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok || subject.UserID <= 0 {
		response.Unauthorized(c, "authentication_required")
		return
	}
	var body struct {
		RequestID  *string   `json:"request_id"`
		AccountID  *int64    `json:"account_id"`
		SpeakerIDs *[]string `json:"speaker_ids"`
		Reason     *string   `json:"reason"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || decoder.Decode(&struct{}{}) != io.EOF || body.RequestID == nil || body.AccountID == nil || body.SpeakerIDs == nil || body.Reason == nil {
		voiceSlotError(c, voiceassets.ErrSlotRequest)
		return
	}
	change := voiceassets.SlotImport{RequestID: *body.RequestID, AccountID: *body.AccountID, SpeakerIDs: *body.SpeakerIDs, Reason: strings.TrimSpace(*body.Reason)}
	if change.Validate() != nil || c.GetHeader("Idempotency-Key") != change.RequestID {
		voiceSlotError(c, voiceassets.ErrSlotRequest)
		return
	}
	value, err := h.voiceInventory.ImportSlots(c.Request.Context(), change, subject.UserID)
	if err != nil {
		voiceSlotError(c, err)
		return
	}
	response.Success(c, value)
}

// AssignOrganizationVoiceCloneSlots reserves count more inventory slots for an organization.
func (h *AdminAPIKeyHandler) AssignOrganizationVoiceCloneSlots(c *gin.Context) {
	user, ok := h.voiceSlotOrganization(c)
	if !ok {
		return
	}
	if h.voiceInventory == nil {
		voiceSlotError(c, mediatasks.ErrUnavailable)
		return
	}
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok || subject.UserID <= 0 {
		response.Unauthorized(c, "authentication_required")
		return
	}
	var body struct {
		RequestID       *string `json:"request_id"`
		ExpectedUserID  *int64  `json:"expected_user_id"`
		ExpectedVersion *int64  `json:"expected_version"`
		Count           *int64  `json:"count"`
		Reason          *string `json:"reason"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || decoder.Decode(&struct{}{}) != io.EOF || body.RequestID == nil || body.ExpectedUserID == nil || body.ExpectedVersion == nil || body.Count == nil || body.Reason == nil {
		voiceSlotError(c, voiceassets.ErrSlotRequest)
		return
	}
	change := voiceassets.SlotAssign{RequestID: *body.RequestID, ExpectedUserID: *body.ExpectedUserID, ExpectedVersion: *body.ExpectedVersion, Count: *body.Count, Reason: strings.TrimSpace(*body.Reason)}
	if change.Validate() != nil || c.GetHeader("Idempotency-Key") != change.RequestID {
		voiceSlotError(c, voiceassets.ErrSlotRequest)
		return
	}
	value, err := h.voiceInventory.AssignOrganizationSlots(c.Request.Context(), user.ID, user.AllowedGroups, change, subject.UserID)
	if err != nil {
		voiceSlotError(c, err)
		return
	}
	response.Success(c, organizationSlotSummary{value, user.OrganizationID, user.OrganizationIssuer, user.OrganizationEnvironment})
}
