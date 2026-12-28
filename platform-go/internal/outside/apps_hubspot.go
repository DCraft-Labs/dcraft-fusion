package outside

// HubSpot. The permanent delete of a contact for GDPR:
// https://developers.hubspot.com/docs/api-reference/legacy/crm/objects/contacts/gdpr/gdpr-delete-contact
// (the plain DELETE only archives for 90 days). Contacts by e-mail:
// https://developers.hubspot.com/docs/api-reference/legacy/crm/objects/contacts/batch/get-contacts
// What HubSpot keeps: https://knowledge.hubspot.com/privacy-and-consent/how-do-i-perform-a-gdpr-delete-in-hubspot
//
// The contact is deleted by its id. Deleting by an address that no contact has would put the address on
// HubSpot's block list, which nobody has approved.

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"dcraft/platform/internal/connect/appkit"
)

var hubspotBase = "https://api.hubapi.com" // another one in tests

type hubspot struct {
	c      *appkit.Client
	noMore bool // the second addresses could not be searched
}

func openHubSpot(p *place) (app, error) {
	token, err := secret(p)
	if err != nil {
		return nil, err
	}
	return &hubspot{c: bearer("HubSpot", 4, token)}, nil
}

func (h *hubspot) check(ctx context.Context) error {
	return h.c.Get(ctx, hubspotBase+"/crm/v3/objects/contacts?limit=1", nil)
}

type hubspotContacts struct {
	Results []struct {
		ID         string            `json:"id"`
		Properties map[string]string `json:"properties"`
	} `json:"results"`
}

func (h *hubspot) find(ctx context.Context, mails []string, _ *kept) ([]found, error) {
	want := []string{"email", "hs_additional_emails"}
	var ids []string
	take := func(in *hubspotContacts) {
		// Only a contact that really has one of the addresses. A search by words can find more.
		for _, c := range in.Results {
			have := append(strings.Split(c.Properties["hs_additional_emails"], ";"), c.Properties["email"])
			if slices.ContainsFunc(have, func(a string) bool { return slices.Contains(mails, strings.ToLower(strings.TrimSpace(a))) }) {
				ids = append(ids, c.ID)
			}
		}
	}
	for _, mail := range mails {
		var byAddress, bySecond hubspotContacts
		if _, err := h.c.JSON(ctx, http.MethodPost, hubspotBase+"/crm/v3/objects/contacts/batch/read",
			obj{"idProperty": "email", "inputs": []obj{{"id": mail}}, "properties": want}, &byAddress); err != nil {
			return nil, err
		}
		take(&byAddress)
		_, err := h.c.JSON(ctx, http.MethodPost, hubspotBase+"/crm/v3/objects/contacts/search", obj{"limit": 100, "properties": want,
			"filterGroups": []obj{{"filters": []obj{{"propertyName": "hs_additional_emails", "operator": "CONTAINS_TOKEN", "value": mail}}}}}, &bySecond)
		if appkit.Status(err) == http.StatusBadRequest {
			h.noMore = true
		} else if err != nil {
			return nil, err
		}
		take(&bySecond)
	}
	slices.Sort(ids)
	if ids = slices.Compact(ids); len(ids) == 0 {
		return nil, nil
	}
	return []found{{name: "contacts", how: "by e-mail address", ids: ids}}, nil
}

func (h *hubspot) erase(ctx context.Context, _ string, ids []string, _ *kept) (gone []string, err error) {
	for _, id := range ids {
		_, err := h.c.JSON(ctx, http.MethodPost, hubspotBase+"/crm/v3/objects/contacts/gdpr-delete", obj{"objectId": id}, nil)
		if err != nil && appkit.Status(err) != http.StatusNotFound {
			return gone, err
		}
		gone = append(gone, id)
	}
	return gone, nil
}

func (h *hubspot) after(context.Context, map[string][]string, *kept) []found { return nil }

func (h *hubspot) notes() []string {
	out := []string{"HubSpot may take up to 30 days to purge a deleted contact completely. It keeps analytics without the contact's details, " +
		"keeps the address on a list so that it is not imported again, and does not remove blog comments. A form, an e-mail or the API can " +
		"make a new contact with the same address."}
	if h.noMore {
		out = append(out, "HubSpot refused the search among second addresses, so a contact that has this address only as a second one may not be found.")
	}
	return out
}

func (h *hubspot) close() { h.c.Close() }
