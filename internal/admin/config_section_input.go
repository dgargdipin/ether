package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

type configSectionDocument struct {
	Section          string                    `json:"section,omitempty"`
	Value            json.RawMessage           `json:"value"`
	Warnings         []FieldError              `json:"warnings,omitempty"`
	DefaultUserAgent string                    `json:"defaultUserAgent,omitempty"`
	Environment      *configSectionEnvironment `json:"environment,omitempty"`
}

type configSectionEnvironment struct {
	OperatorReleaseBlocklistURLs  []string                      `json:"operatorReleaseBlocklistUrls"`
	ReleaseBlocklistURLs          bool                          `json:"releaseBlocklistUrls"`
	ReleaseHealthHubURL           bool                          `json:"releaseHealthHubUrl"`
	OperatorReleaseHealthHubURL   string                        `json:"operatorReleaseHealthHubUrl"`
	OperatorReleaseHealthDefaults *config.ReleaseHealthDefaults `json:"operatorReleaseHealthDefaults"`
}

func decodeConfigSection(field string, body json.RawMessage) (json.RawMessage, error) {
	body = bytes.TrimSpace(body)
	if !json.Valid(body) {
		return nil, errBadJSON
	}
	if body[0] == '{' {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return nil, err
		}
		if _, hasValue := fields["value"]; hasValue {
			for key := range fields {
				switch key {
				case "section", "value", "warnings", "defaultUserAgent", "environment":
				default:
					return nil, fmt.Errorf("unknown settings field %q", key)
				}
			}
			if err := rejectDuplicateKeys(body, "value", "section", "warnings", "defaultUserAgent", "environment"); err != nil {
				return nil, err
			}
			var doc configSectionDocument
			if err := strictDecode(body, &doc); err != nil {
				return nil, err
			}
			if section, hasSection := fields["section"]; hasSection {
				if bytes.Equal(section, []byte("null")) || (doc.Section != field && configSections[doc.Section] != field) {
					return nil, errors.New("the settings section does not match")
				}
			} else if len(fields) != 1 {
				return nil, errors.New("the settings section is missing")
			}
			if (fields["environment"] != nil && field != "usenet") ||
				(fields["defaultUserAgent"] != nil && field != "clientIdentity") {
				return nil, errors.New("unexpected information for this settings section")
			}
			body = doc.Value
		}
	}

	typ := configSectionType(field)
	if typ == nil {
		return nil, errors.New("no such config section")
	}
	if field == "plex" {
		if _, err := validatePlexClaimInput(body); err != nil {
			return nil, err
		}
	}
	if typ.Kind() == reflect.Struct && body[0] != '{' {
		return nil, errors.New("settings must be an object")
	}
	if typ.Kind() == reflect.Slice && body[0] != '[' && !bytes.Equal(body, []byte("null")) {
		return nil, errors.New("settings must be a list")
	}
	value, err := canonicalSectionValue(body, typ)
	if err != nil {
		return nil, err
	}
	if err := strictDecode(value, reflect.New(typ).Interface()); err != nil {
		return nil, err
	}
	return value, nil
}

func configSectionType(field string) reflect.Type {
	for _, member := range reflect.VisibleFields(reflect.TypeFor[config.Config]()) {
		if name, _, _ := strings.Cut(member.Tag.Get("json"), ","); name == field {
			return member.Type
		}
	}
	return nil
}

// Use the schema's spelling before merging, so case-insensitive struct fields
// can update existing values and map keys retain their exact spelling.
func canonicalSectionValue(raw json.RawMessage, typ reflect.Type) (json.RawMessage, error) {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch {
	case raw[0] == '{' && (typ.Kind() == reflect.Struct || typ.Kind() == reflect.Map):
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		canonical := make(map[string]json.RawMessage, len(fields))
		for key, value := range fields {
			name := key
			var member reflect.Type
			if typ.Kind() == reflect.Map {
				member = typ.Elem()
			} else {
				name, member = sectionMember(typ, key)
				if member == nil {
					return nil, fmt.Errorf("unknown settings field %q", key)
				}
			}
			if _, exists := canonical[name]; exists {
				return nil, fmt.Errorf("duplicate settings field %q", name)
			}
			normalized, err := canonicalSectionValue(value, member)
			if err != nil {
				return nil, err
			}
			canonical[name] = normalized
		}
		return json.Marshal(canonical)
	case raw[0] == '[' && (typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array):
		var values []json.RawMessage
		if err := json.Unmarshal(raw, &values); err != nil {
			return nil, err
		}
		for i, value := range values {
			normalized, err := canonicalSectionValue(value, typ.Elem())
			if err != nil {
				return nil, err
			}
			values[i] = normalized
		}
		return json.Marshal(values)
	default:
		return raw, nil
	}
}

func sectionMember(typ reflect.Type, key string) (string, reflect.Type) {
	var foldedName string
	var foldedType reflect.Type
	for _, field := range reflect.VisibleFields(typ) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		if name == key {
			return name, field.Type
		}
		if foldedType == nil && strings.EqualFold(name, key) {
			foldedName, foldedType = name, field.Type
		}
	}
	return foldedName, foldedType
}
