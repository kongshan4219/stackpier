// Package dns provides stateless Cloudflare DNS record management reusing StackPier credentials.
package dns

import (
	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

const ProtectedReasonACMEChallenge = "acme_challenge_active"

type Record struct {
	ID              string  `json:"id"`
	ZoneID          string  `json:"zone_id"`
	ZoneName        string  `json:"zone_name"`
	Type            string  `json:"type"`
	Name            string  `json:"name"`
	Content         string  `json:"content"`
	TTL             int     `json:"ttl"`
	Proxied         bool    `json:"proxied"`
	Proxiable       bool    `json:"proxiable"`
	Priority        *int    `json:"priority,omitempty"`
	Data            any     `json:"data,omitempty"`
	Comment         string  `json:"comment"`
	Editable        bool    `json:"editable"`
	Protected       bool    `json:"protected"`
	ProtectedReason string  `json:"protected_reason,omitempty"`
	CreatedOn       *string `json:"created_on"`
	ModifiedOn      *string `json:"modified_on"`
}

type ListFilter struct {
	Type string
	Q    string
}

type ListResult struct {
	Records []Record
	Zone    cloudflare.Zone
}

type RecordDataInput struct {
	Flags    *int    `json:"flags,omitempty"`
	Tag      *string `json:"tag,omitempty"`
	Value    *string `json:"value,omitempty"`
	Priority *int    `json:"priority,omitempty"`
	Weight   *int    `json:"weight,omitempty"`
	Port     *int    `json:"port,omitempty"`
	Target   *string `json:"target,omitempty"`
}

type CreateInput struct {
	Type     string           `json:"type"`
	Name     string           `json:"name"`
	Content  string           `json:"content"`
	TTL      *int             `json:"ttl,omitempty"`
	Proxied  *bool            `json:"proxied,omitempty"`
	Priority *int             `json:"priority,omitempty"`
	Data     *RecordDataInput `json:"data,omitempty"`
	Comment  string           `json:"comment"`
}

type PatchInput struct {
	Type               *string          `json:"type,omitempty"`
	Name               *string          `json:"name,omitempty"`
	Content            *string          `json:"content,omitempty"`
	TTL                *int             `json:"ttl,omitempty"`
	Proxied            *bool            `json:"proxied,omitempty"`
	Priority           *int             `json:"priority,omitempty"`
	Data               *RecordDataInput `json:"data,omitempty"`
	Comment            *string          `json:"comment,omitempty"`
	ExpectedModifiedOn *string          `json:"expected_modified_on,omitempty"`
}
