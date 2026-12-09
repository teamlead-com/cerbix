package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// listChannels lists a project's notification channels (viewer+).
func (h *Handler) listChannels(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectAccess(w, r, r.PathValue("projectID"), authz.ActionProjectRead)
	if !ok {
		return
	}
	channels, err := h.store.ListChannelsByProject(r.Context(), proj.ID)
	if err != nil {
		h.serverError(w, "list_channels", err)
		return
	}
	out, err := h.channelsOut(r.Context(), channels)
	if err != nil {
		h.serverError(w, "only_route_for", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// createChannelRequest is the POST body (openapi CreateNotificationChannel). recipient,
// recipient_user_id, number and fallback_channel_id belong to the sms and voice types (FR-041a §4.3,
// FR-041c §6.3).
type createChannelRequest struct {
	Type              string            `json:"type" contract:"required"`
	Name              string            `json:"name" contract:"required"`
	Config            map[string]string `json:"config"`
	Enabled           *bool             `json:"enabled"`
	Recipient         *string           `json:"recipient"`
	RecipientUserID   *string           `json:"recipient_user_id" contract:"format=uuid"`
	Number            *string           `json:"number"`
	FallbackChannelID *string           `json:"fallback_channel_id" contract:"format=uuid"`
}

func (b createChannelRequest) hasPhoneFields() bool {
	return b.Recipient != nil || b.RecipientUserID != nil || b.Number != nil || b.FallbackChannelID != nil
}

// emptyIDsOmitted reads the body's optional ids sent as "" as the fields left out, before anything
// asks whether they are present (iter-0232 round 5): on every type, and in either recipient mode.
func (b *createChannelRequest) emptyIDsOmitted() {
	emptyIDsOmitted(&b.RecipientUserID, &b.FallbackChannelID)
}

// updateChannelRequest is the PATCH body (openapi UpdateNotificationChannel). fallback_channel_id
// tells an absent field (keep) from an explicit null (clear); an empty string is the field left out
// (iter-0232 round 5), as an empty recipient_user_id is.
type updateChannelRequest struct {
	Name              *string           `json:"name"`
	Config            map[string]string `json:"config"`
	Enabled           *bool             `json:"enabled"`
	Recipient         *string           `json:"recipient"`
	RecipientUserID   *string           `json:"recipient_user_id" contract:"format=uuid"`
	Number            *string           `json:"number"`
	FallbackChannelID optionalNullID    `json:"fallback_channel_id" contract:"type=string,format=uuid"`
}

func (b updateChannelRequest) hasPhoneFields() bool {
	return b.Recipient != nil || b.RecipientUserID != nil || b.Number != nil || b.FallbackChannelID.Present
}

// emptyIDsOmitted reads the body's optional ids sent as "" as the fields left out, before anything
// asks whether they are present (iter-0232 round 5).
func (b *updateChannelRequest) emptyIDsOmitted() {
	emptyIDsOmitted(&b.RecipientUserID)
	if id := b.FallbackChannelID.ID; id != nil && *id == "" {
		b.FallbackChannelID = optionalNullID{}
	}
}

// optionalNullID is a PATCH field with three states and a value: absent (Present false), null (ID
// nil), or a string — "" included, which emptyIDsOmitted then reads as absent.
type optionalNullID struct {
	Present bool
	ID      *string
}

func (o *optionalNullID) UnmarshalJSON(b []byte) error {
	o.Present, o.ID = true, nil
	if string(b) == "null" {
		return nil
	}
	var id string
	if err := json.Unmarshal(b, &id); err != nil {
		return err
	}
	o.ID = &id
	return nil
}

// errPhoneFieldsOnOtherType answers a phone field sent for one of the four other types.
const errPhoneFieldsOnOtherType = "recipient, recipient_user_id, number and fallback_channel_id belong to sms and voice channels only"

// createChannel creates a notification channel (editor+). An sms or voice channel follows D28 and
// its own gates (createPhoneChannel): the project's visibility first (404), then D28 alone — so a
// token whose list is only project:manage creates a `number` channel (FR-041a review P1-2). The four
// text types keep project:write, judged before the body is read, exactly as before.
func (h *Handler) createChannel(w http.ResponseWriter, r *http.Request) {
	proj, ok := h.projectVisible(w, r, r.PathValue("projectID"))
	if !ok {
		return
	}
	if !h.mayWriteChannels(r, proj) && !(h.phoneAuthority(r, proj) != phoneAuthNone && phoneChannelBody(r)) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	var body createChannelRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	body.emptyIDsOmitted()
	if domain.IsPhoneChannelType(domain.ChannelType(body.Type)) {
		h.createPhoneChannel(w, r, proj, body)
		return
	}
	if !h.mayWriteChannels(r, proj) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if body.hasPhoneFields() {
		writeError(w, http.StatusBadRequest, errPhoneFieldsOnOtherType)
		return
	}
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	ch := domain.NotificationChannel{
		ProjectID: proj.ID,
		Type:      domain.ChannelType(body.Type),
		Name:      body.Name,
		Config:    body.Config,
		Enabled:   enabled,
	}
	if !textWithin(w, domain.TextFieldName, ch.Name, alerttext.NameMax) { // FR-044: a text type stores it as sent
		return
	}
	// FR-047 D1–D4: the config as sent, nothing stored to compare with. An unknown type is not judged
	// there and gets Validate's answer, as before.
	if err := domain.CheckChannelConfig(ch.Type, body.Config, nil); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := ch.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := h.store.CreateNotificationChannel(r.Context(), ch)
	if err != nil {
		h.serverError(w, "create_channel", err)
		return
	}
	writeJSON(w, http.StatusCreated, created.Redacted())
}

// updateChannel edits a notification channel (editor+): its name, its config, its
// enabled flag, or any combination of the three — every field is optional, and a
// body naming none of them is a 400 rather than a silent no-op. Disabled is not
// deleted — the config survives a pause; delivery skips disabled channels.
//
// `type` is not editable: another type requires another config, which is a new
// channel and not an edit; the strict decoder answers a body carrying one with a
// 400 naming the field. Secrets are merged rather than overwritten
// (domain.MergeChannelConfig) because the API never sends them out, so a form that
// posts back what it was given would blank them.
func (h *Handler) updateChannel(w http.ResponseWriter, r *http.Request) {
	ch, err := h.store.GetNotificationChannel(r.Context(), r.PathValue("channelID"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "get_channel", err)
		return
	}
	proj, ok := h.channelProjectAccess(w, r, ch)
	if !ok {
		return
	}
	var body updateChannelRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	body.emptyIDsOmitted()
	if domain.IsPhoneChannelType(ch.Type) {
		h.updatePhoneChannel(w, r, ch, proj, body)
		return
	}
	if body.hasPhoneFields() {
		writeError(w, http.StatusBadRequest, errPhoneFieldsOnOtherType)
		return
	}
	if body.Enabled == nil && body.Name == nil && body.Config == nil {
		writeError(w, http.StatusBadRequest, "enabled, name or config is required")
		return
	}
	if body.Name != nil || body.Config != nil {
		edited := ch
		if body.Name != nil {
			// FR-044 D3, counted as this door stores it — trimmed; rule 2 keeps the stored bytes.
			name, ok := textChange(w, domain.TextFieldName, strings.TrimSpace(*body.Name), ch.Name, alerttext.NameMax)
			if !ok {
				return
			}
			edited.Name = name
		}
		if body.Config != nil {
			// FR-047 D3–D4: the keys the patch names, judged as sent and BEFORE the merge, which drops a
			// blank secret; a key sent byte for byte as stored is not judged by D1.
			if err := domain.CheckChannelConfig(ch.Type, body.Config, ch.Config); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			edited.Config = domain.MergeChannelConfig(ch.Config, body.Config)
		}
		if err := edited.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		updated, err := h.store.UpdateNotificationChannel(r.Context(), edited)
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		if err != nil {
			h.serverError(w, "update_channel", err)
			return
		}
		ch = updated
	}
	if body.Enabled != nil {
		if err := h.store.SetNotificationChannelEnabled(r.Context(), ch.ID, *body.Enabled); err != nil {
			if targetGone(w, err) { // deleted after the access check (iter-0232 round 7)
				return
			}
			h.serverError(w, "set_channel_enabled", err)
			return
		}
		ch.Enabled = *body.Enabled
	}
	writeJSON(w, http.StatusOK, ch.Redacted())
}

// deleteChannel removes a notification channel (editor+ on its project). A channel that phone channels
// name as their fallback is refused with 409 fallback_in_use (FR-041c §6.3).
func (h *Handler) deleteChannel(w http.ResponseWriter, r *http.Request) {
	ch, err := h.store.GetNotificationChannel(r.Context(), r.PathValue("channelID"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		h.serverError(w, "get_channel", err)
		return
	}
	proj, ok := h.channelProjectAccess(w, r, ch)
	if !ok {
		return
	}
	if domain.IsPhoneChannelType(ch.Type) {
		h.deletePhoneChannel(w, r, ch, proj)
		return
	}
	err = h.store.DeleteNotificationChannel(r.Context(), ch.ID)
	var inUse *domain.FallbackInUseError
	switch {
	case errors.As(err, &inUse):
		writeJSON(w, http.StatusConflict, fallbackInUseBody{Error: inUse.Error(), Reason: reasonFallbackInUse,
			PhoneChannels: inUse.PhoneChannels})
		return
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
		return
	case err != nil:
		h.serverError(w, "delete_channel", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// reasonFallbackInUse is the 409 of a channel's DELETE while phone channels name it as their fallback
// (FR-041c §6.3); its body lists them (openapi FallbackInUseError), so it is not a ReasonError.
const reasonFallbackInUse = "fallback_in_use"

// fallbackInUseBody is the 409 `fallback_in_use`: the phone channels the channel backs, by id and name.
type fallbackInUseBody struct {
	Error         string              `json:"error"`
	Reason        string              `json:"reason"`
	PhoneChannels []domain.ChannelRef `json:"phone_channels"`
}

// listMonitorChannels lists the channels linked to a monitor (viewer+).
func (h *Handler) listMonitorChannels(w http.ResponseWriter, r *http.Request) {
	mon, _, ok := h.monitorAccess(w, r, authz.ActionProjectRead)
	if !ok {
		return
	}
	channels, err := h.store.ListMonitorChannels(r.Context(), mon.ID)
	if err != nil {
		h.serverError(w, "list_monitor_channels", err)
		return
	}
	out, err := h.channelsOut(r.Context(), channels)
	if err != nil {
		h.serverError(w, "only_route_for", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// redactChannels blanks secret config values in a channel slice before it is
// returned to a client. List responses are visible to viewers, so decrypted
// credentials (bot tokens, SMTP passwords, secret-bearing webhook URLs) must
// never leave the server in them.
func redactChannels(chs []domain.NotificationChannel) []domain.NotificationChannel {
	out := make([]domain.NotificationChannel, len(chs))
	for i, ch := range chs {
		out[i] = ch.Redacted()
	}
	return out
}

// channelsOut is chs as a channel answer carries them: secrets blanked (redactChannels), and every
// sms and voice channel with its `only_route_for` (FR-041a §4.3), which the store computes with the
// route predicate itself. A list without a phone channel reads nothing more and is answered exactly
// as before (P14).
func (h *Handler) channelsOut(ctx context.Context, chs []domain.NotificationChannel) ([]domain.NotificationChannel, error) {
	out := redactChannels(chs)
	var ids []string
	for _, ch := range out {
		if domain.IsPhoneChannelType(ch.Type) {
			ids = append(ids, ch.ID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	routes, err := h.store.PhoneChannelsOnlyRouteFor(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if domain.IsPhoneChannelType(out[i].Type) {
			out[i].SetOnlyRouteFor(routes[out[i].ID])
		}
	}
	return out, nil
}

// writeChannel answers with one channel as channelsOut shapes it, or a 500 when its only_route_for
// cannot be read.
func (h *Handler) writeChannel(w http.ResponseWriter, r *http.Request, status int, ch domain.NotificationChannel) {
	out, err := h.channelsOut(r.Context(), []domain.NotificationChannel{ch})
	if err != nil {
		h.serverError(w, "only_route_for", err)
		return
	}
	writeJSON(w, status, out[0])
}

// linkMonitorChannel links a channel to a monitor (editor+). The channel must be
// in the monitor's project.
func (h *Handler) linkMonitorChannel(w http.ResponseWriter, r *http.Request) {
	mon, _, ok := h.monitorAccess(w, r, authz.ActionProjectWrite)
	if !ok {
		return
	}
	var body struct {
		ChannelID string `json:"channel_id"`
	}
	if !decodeJSON(w, r, &body) || !h.requiredIDs(w, &body.ChannelID) {
		return
	}
	if err := h.store.LinkMonitorChannel(r.Context(), mon.ID, body.ChannelID); h.routingReferenceError(w, "link_monitor_channel", err) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// unlinkMonitorChannel removes a monitor↔channel link (editor+). A link that is not there answers
// 404 "not found", as every other delete of a nested object does (iter-0232 round 3).
func (h *Handler) unlinkMonitorChannel(w http.ResponseWriter, r *http.Request) {
	mon, _, ok := h.monitorAccess(w, r, authz.ActionProjectWrite)
	if !ok {
		return
	}
	if err := h.store.UnlinkMonitorChannel(r.Context(), mon.ID, r.PathValue("channelID")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		h.serverError(w, "unlink_monitor_channel", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
