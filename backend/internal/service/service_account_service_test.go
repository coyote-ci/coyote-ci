package service

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

func TestServiceAccountValidation(t *testing.T) {
	service := NewServiceAccountService(nil)
	ctx, id, actor := t.Context(), uuid.NewString(), domain.AuditActor{}
	longDescription := strings.Repeat("a", 1001)
	longName := strings.Repeat("a", 121)
	for _, test := range []struct {
		name, slug, displayName string
		description             *string
		want                    error
	}{
		{"uppercase", "Website", "Website", nil, ErrServiceAccountSlugInvalid},
		{"double hyphen", "web--site", "Website", nil, ErrServiceAccountSlugInvalid},
		{"slug too long", strings.Repeat("a", 64), "Website", nil, ErrServiceAccountSlugInvalid},
		{"blank display name", "website", " \t", nil, ErrServiceAccountNameInvalid},
		{"display name too long", "website", longName, nil, ErrServiceAccountNameInvalid},
		{"description too long", "website", "Website", &longDescription, ErrServiceAccountDescriptionInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := service.Create(ctx, test.slug, test.displayName, test.description, actor); !errors.Is(err, test.want) {
				t.Fatalf("expected %v, got %v", test.want, err)
			}
		})
	}
	for _, test := range []struct {
		name string
		want error
		run  func() error
	}{
		{"inspect id", ErrServiceAccountIDInvalid, func() error { _, _, err := service.Inspect(ctx, "invalid"); return err }},
		{"status id", ErrServiceAccountIDInvalid, func() error { _, err := service.SetActive(ctx, "invalid", true, actor); return err }},
		{"update id", ErrServiceAccountIDInvalid, func() error {
			_, err := service.Update(ctx, "invalid", domain.ServiceAccountPatch{}, actor)
			return err
		}},
		{"update display name", ErrServiceAccountNameInvalid, func() error {
			_, err := service.Update(ctx, id, domain.ServiceAccountPatch{DisplayName: &longName}, actor)
			return err
		}},
		{"update description", ErrServiceAccountDescriptionInvalid, func() error {
			_, err := service.Update(ctx, id, domain.ServiceAccountPatch{DescriptionSet: true, Description: &longDescription}, actor)
			return err
		}},
		{"grant account id", ErrServiceAccountIDInvalid, func() error { _, err := service.Grant(ctx, "invalid", id, "viewer", actor); return err }},
		{"grant project id", ErrServiceAccountProjectIDInvalid, func() error { _, err := service.Grant(ctx, id, "invalid", "viewer", actor); return err }},
		{"grant role", ErrServiceAccountGrantRoleInvalid, func() error { _, err := service.Grant(ctx, id, id, "owner", actor); return err }},
		{"remove project id", ErrServiceAccountProjectIDInvalid, func() error { return service.RemoveGrant(ctx, id, "invalid", actor) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.run(); !errors.Is(err, test.want) {
				t.Fatalf("expected %v, got %v", test.want, err)
			}
		})
	}
}
