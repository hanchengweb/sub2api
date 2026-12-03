package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/voiceassets"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type voiceInventoryFixture struct {
	calls  int
	err    error
	actor  int64
	filter voiceassets.InventoryFilter
	imp    voiceassets.SlotImport
	assign voiceassets.SlotAssign
	groups []int64
}

func (m *voiceInventoryFixture) inventory(f voiceassets.InventoryFilter) *voiceassets.Inventory {
	m.calls++
	m.filter = f
	ten := 10
	return &voiceassets.Inventory{Matched: 1, Limit: f.Limit, Offset: f.Offset, Counts: &voiceassets.InventoryCounts{Total: 1},
		Slots: []voiceassets.SlotDetail{{Ref: "0123456789ab", Label: "S_****abcd·3f9a", AccountID: 7, State: "free", RemainingTrainings: &ten, MaxTrainings: 15}}}
}
func (m *voiceInventoryFixture) SlotInventory(_ context.Context, f voiceassets.InventoryFilter) (*voiceassets.Inventory, error) {
	return m.inventory(f), m.err
}
func (m *voiceInventoryFixture) OrganizationSlotItems(_ context.Context, f voiceassets.InventoryFilter) (*voiceassets.Inventory, error) {
	return m.inventory(f), m.err
}
func (m *voiceInventoryFixture) ImportSlots(_ context.Context, c voiceassets.SlotImport, actor int64) (*voiceassets.ImportResult, error) {
	m.calls++
	m.actor, m.imp = actor, c
	return &voiceassets.ImportResult{RequestID: c.RequestID, AccountID: c.AccountID, Submitted: len(c.SpeakerIDs), Imported: len(c.SpeakerIDs)}, m.err
}
func (m *voiceInventoryFixture) AssignOrganizationSlots(_ context.Context, id int64, groups []int64, c voiceassets.SlotAssign, actor int64) (*voiceassets.SlotSummary, error) {
	m.calls++
	m.actor, m.assign, m.groups = actor, c, groups
	return &voiceassets.SlotSummary{UserID: id, Managed: true, Version: c.ExpectedVersion + 1, Total: c.Count, RequestID: c.RequestID}, m.err
}

func voiceInventoryRouter(m *voiceInventoryFixture) *gin.Engine {
	gin.SetMode(gin.TestMode)
	svc := newStubAdminService()
	svc.users = []service.User{{ID: 42, AccountType: service.AccountTypeOrganizationService, OrganizationIssuer: "wemoreai-ops", OrganizationEnvironment: "test", OrganizationID: "college", AllowedGroups: []int64{4}}}
	h := NewAdminAPIKeyHandler(svc, nil)
	h.SetVoiceSlotManager(&voiceSlotManagerFixture{})
	h.SetVoiceInventoryManager(m)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9}) })
	r.GET("/voice-clone-slots/inventory", h.VoiceCloneSlotInventory)
	r.POST("/voice-clone-slots/import", h.ImportVoiceCloneSlots)
	r.GET("/org/:issuer/:environment/:organization_id/voice-clone-slots/items", h.OrganizationVoiceCloneSlotItems)
	r.POST("/org/:issuer/:environment/:organization_id/voice-clone-slots/assign", h.AssignOrganizationVoiceCloneSlots)
	return r
}

func voicePost(r *gin.Engine, path, body, key string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", path, bytes.NewBufferString(body))
	req.Header.Set("Idempotency-Key", key)
	r.ServeHTTP(rec, req)
	return rec
}

func TestVoiceInventoryEndpointsReturnMaskedSlotsOnly(t *testing.T) {
	m := &voiceInventoryFixture{}
	r := voiceInventoryRouter(m)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/voice-clone-slots/inventory?assignment=unassigned&state=free&limit=50&offset=10", nil))
	require.Equal(t, 200, rec.Code)
	require.Equal(t, voiceassets.InventoryFilter{Assignment: "unassigned", State: "free", Limit: 50, Offset: 10}, m.filter)
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var payload map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	slot := payload["data"].(map[string]any)["slots"].([]any)[0].(map[string]any)
	require.Equal(t, "S_****abcd·3f9a", slot["slot_label"])
	require.Equal(t, 10.0, slot["remaining_trainings"])
	require.Equal(t, 15.0, slot["max_trainings"])
	require.NotContains(t, slot, "speaker_id")

	// Defaults to 100; bad values are refused instead of widening the list.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/voice-clone-slots/inventory", nil))
	require.Equal(t, 200, rec.Code)
	require.Equal(t, 100, m.filter.Limit)
	calls := m.calls
	for _, q := range []string{"limit=0", "limit=501", "limit=x", "offset=-1", "state=bogus", "assignment=all"} {
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest("GET", "/voice-clone-slots/inventory?"+q, nil))
		require.Equal(t, 400, rec.Code, q)
	}
	require.Equal(t, calls, m.calls)

	// One organization's list is pinned to that organization whatever the query says.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/org/wemoreai-ops/test/college/voice-clone-slots/items?assignment=unassigned", nil))
	require.Equal(t, 200, rec.Code)
	require.EqualValues(t, 42, m.filter.UserID)
	require.Empty(t, m.filter.Assignment)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/org/wemoreai-ops/production/college/voice-clone-slots/items", nil))
	require.Equal(t, 409, rec.Code)
}

func TestVoiceImportEndpointIsStrictAndNeverEchoesSpeakers(t *testing.T) {
	id := uuid.NewString()
	valid := `{"request_id":"` + id + `","account_id":7,"speaker_ids":["S_secret_one","bad"],"reason":"buy 100"}`
	for _, body := range []string{
		strings.Replace(valid, `"account_id":7,`, "", 1), strings.Replace(valid, `"reason":"buy 100"`, `"reason":null`, 1),
		strings.Replace(valid, `["S_secret_one","bad"]`, `"S_secret_one"`, 1), strings.Replace(valid, `"account_id":7`, `"account_id":7.5`, 1),
		strings.Replace(valid, `"account_id":7`, `"account_id":0`, 1), strings.Replace(valid, `"reason":"buy 100"`, `"reason":" "`, 1),
		valid[:len(valid)-1] + `,"api_key":"x"}`, valid + ` {}`,
		`{"request_id":"` + id + `","account_id":7,"speaker_ids":[` + strings.Repeat(`"S_x",`, 201) + `"S_x"],"reason":"r"}`,
		`{"request_id":"` + id + `","account_id":7,"speaker_ids":["S_x"],"reason":"` + strings.Repeat("r", 64<<10) + `"}`,
	} {
		m := &voiceInventoryFixture{}
		rec := voicePost(voiceInventoryRouter(m), "/voice-clone-slots/import", body, id)
		require.Equal(t, 400, rec.Code, body[:min(len(body), 120)])
		require.Zero(t, m.calls)
		require.NotContains(t, rec.Body.String(), "S_secret_one")
	}
	m := &voiceInventoryFixture{}
	rec := voicePost(voiceInventoryRouter(m), "/voice-clone-slots/import", valid, uuid.NewString())
	require.Equal(t, 400, rec.Code, "the idempotency key must be the request id")
	require.Zero(t, m.calls)

	rec = voicePost(voiceInventoryRouter(m), "/voice-clone-slots/import", valid, id)
	require.Equal(t, 200, rec.Code)
	require.EqualValues(t, 9, m.actor)
	require.Equal(t, []string{"S_secret_one", "bad"}, m.imp.SpeakerIDs)
	require.NotContains(t, rec.Body.String(), "S_secret_one")

	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{voiceassets.ErrSlotAccount, 409, "voice_clone_slot_account_invalid"}, {voiceassets.ErrSlotIdempotency, 409, "voice_clone_slot_idempotency_conflict"},
		{errors.New("S_secret_one provider detail"), 503, "voice_clone_slots_unavailable"},
	} {
		rec = voicePost(voiceInventoryRouter(&voiceInventoryFixture{err: tc.err}), "/voice-clone-slots/import", valid, id)
		require.Equal(t, tc.status, rec.Code)
		require.Contains(t, rec.Body.String(), tc.code)
		require.NotContains(t, rec.Body.String(), "S_secret_one")
	}
}

func TestVoiceAssignEndpointBindsOrganizationAndActor(t *testing.T) {
	id := uuid.NewString()
	valid := `{"request_id":"` + id + `","expected_user_id":42,"expected_version":3,"count":5,"reason":"contract"}`
	for _, body := range []string{
		strings.Replace(valid, `"count":5`, `"count":0`, 1), strings.Replace(valid, `"count":5`, `"count":"5"`, 1), strings.Replace(valid, `"count":5,`, "", 1),
		strings.Replace(valid, `"expected_version":3,`, "", 1), valid[:len(valid)-1] + `,"total_slots":5}`,
	} {
		m := &voiceInventoryFixture{}
		rec := voicePost(voiceInventoryRouter(m), "/org/wemoreai-ops/test/college/voice-clone-slots/assign", body, id)
		require.Equal(t, 400, rec.Code, body)
		require.Zero(t, m.calls)
	}
	m := &voiceInventoryFixture{}
	rec := voicePost(voiceInventoryRouter(m), "/org/wemoreai-ops/test/college/voice-clone-slots/assign", valid, id)
	require.Equal(t, 200, rec.Code)
	require.EqualValues(t, 9, m.actor)
	require.Equal(t, []int64{4}, m.groups)
	require.EqualValues(t, 5, m.assign.Count)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	data := payload["data"].(map[string]any)
	require.Equal(t, "college", data["organization_id"])
	require.Equal(t, id, data["request_id"])
	require.NotContains(t, data, "speaker_id")

	m = &voiceInventoryFixture{}
	rec = voicePost(voiceInventoryRouter(m), "/org/wemoreai-ops/production/college/voice-clone-slots/assign", valid, id)
	require.Equal(t, 409, rec.Code)
	require.Zero(t, m.calls)
	for _, tc := range []struct {
		err  error
		code string
	}{{voiceassets.ErrSlotVersion, "voice_clone_slot_version_conflict"}, {voiceassets.ErrSlotInventory, "voice_clone_slot_inventory_insufficient"}} {
		rec = voicePost(voiceInventoryRouter(&voiceInventoryFixture{err: tc.err}), "/org/wemoreai-ops/test/college/voice-clone-slots/assign", valid, id)
		require.Equal(t, 409, rec.Code)
		require.Contains(t, rec.Body.String(), tc.code)
	}
}
