package authz

import (
	"context"
	"errors"
	"fmt"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

var (
	errLastOwnerDemote = errors.New("the last tenant owner cannot be demoted")
	errLastOwnerRemove = errors.New("the last tenant owner cannot be removed")
)

type atomicMembershipSaver interface {
	SaveMember(ctx context.Context, membership models.Membership, actorIsOwner bool) error
}

type atomicMembershipMutator interface {
	SaveMemberAsActor(ctx context.Context, actorUserID string, membership models.Membership) error
	UpdateRoleAsActor(ctx context.Context, actorUserID, tenantID, userID, role string, revokeSessions bool) error
	RemoveAsActor(ctx context.Context, actorUserID, tenantID, userID string) error
}

func actorRoleInTx(tx *gorm.DB, tenantID, actorUserID string) (string, error) {
	var actor models.Membership
	if err := tenantdb.MustScoped(tx, tenantID).First(&actor, "user_id = ?", actorUserID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", apperror.ErrForbidden
		}
		return "", err
	}
	if actor.Role != "owner" && actor.Role != "admin" {
		return "", apperror.ErrForbidden
	}
	return actor.Role, nil
}

type PostgresMembershipStore struct {
	db *gorm.DB
}

func NewPostgresMembershipStore(db *gorm.DB) *PostgresMembershipStore {
	return &PostgresMembershipStore{db: db}
}

func (s *PostgresMembershipStore) List(ctx context.Context, tenantID string) ([]TenantMemberView, error) {
	var rows []struct {
		UserID      string
		Email       string
		DisplayName string
		Role        string
	}
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tx.Table("memberships m").Select("m.user_id, u.email, u.display_name, m.role").Joins("JOIN users u ON u.id = m.user_id").Where("m.tenant_id = ?", tenantID).Order("m.created_at").Scan(&rows).Error
	}); err != nil {
		return nil, fmt.Errorf("list tenant members: %w", err)
	}
	views := make([]TenantMemberView, 0, len(rows))
	for _, row := range rows {
		views = append(views, TenantMemberView{UserID: row.UserID, Email: row.Email, DisplayName: row.DisplayName, Role: row.Role})
	}
	return views, nil
}

func (s *PostgresMembershipStore) FindUser(ctx context.Context, userID string) (models.User, bool, error) {
	var user models.User
	if err := s.db.WithContext(ctx).First(&user, "id = ?", userID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.User{}, false, nil
		}
		return models.User{}, false, fmt.Errorf("load user: %w", err)
	}
	return user, true, nil
}

func (s *PostgresMembershipStore) Find(ctx context.Context, tenantID, userID string) (models.Membership, bool, error) {
	var membership models.Membership
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		First(&membership, "user_id = ?", userID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Membership{}, false, nil
		}
		return models.Membership{}, false, fmt.Errorf("load tenant membership: %w", err)
	}
	return membership, true, nil
}

func (s *PostgresMembershipStore) Save(ctx context.Context, membership models.Membership) error {
	return s.SaveMember(ctx, membership, true)
}

func (s *PostgresMembershipStore) SaveMember(ctx context.Context, membership models.Membership, actorIsOwner bool) error {
	if err := tenantdb.InTx(ctx, s.db, membership.TenantID, func(tx *gorm.DB) error {
		if err := persistence.LockResourceXact(tx, "membership:"+membership.TenantID, persistence.DefaultXactLockTimeout); err != nil {
			return err
		}
		var existing models.Membership
		err := tenantdb.MustScoped(tx, membership.TenantID).First(&existing, "user_id = ?", membership.UserID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if membership.Role == "owner" && !actorIsOwner {
				return apperror.ErrForbidden
			}
			now := nowUTC()
			if membership.CreatedAt.IsZero() {
				membership.CreatedAt = now
			}
			membership.UpdatedAt = now
			return tx.Create(&membership).Error
		}
		if err != nil {
			return err
		}
		if (existing.Role == "owner" || membership.Role == "owner") && !actorIsOwner {
			return apperror.ErrForbidden
		}
		if existing.Role == "owner" && membership.Role != "owner" {
			var owners int64
			if err := tenantdb.MustScoped(tx, membership.TenantID).Model(&models.Membership{}).
				Where("role = ?", "owner").Count(&owners).Error; err != nil {
				return err
			}
			if owners <= 1 {
				return errLastOwnerDemote
			}
		}
		if err := tenantdb.MustScoped(tx, membership.TenantID).Model(&models.Membership{}).
			Where("user_id = ?", membership.UserID).
			Updates(map[string]any{"role": membership.Role, "updated_at": nowUTC()}).Error; err != nil {
			return err
		}
		if existing.Role != membership.Role {
			return revokeMemberSessions(ctx, tx, membership.TenantID, membership.UserID)
		}
		return nil
	}); err != nil {
		if errors.Is(err, apperror.ErrForbidden) || errors.Is(err, errLastOwnerDemote) {
			return err
		}
		return fmt.Errorf("save tenant member: %w", err)
	}
	return nil
}

func (s *PostgresMembershipStore) SaveMemberAsActor(ctx context.Context, actorUserID string, membership models.Membership) error {
	if err := tenantdb.InTx(ctx, s.db, membership.TenantID, func(tx *gorm.DB) error {
		if err := persistence.LockResourceXact(tx, "membership:"+membership.TenantID, persistence.DefaultXactLockTimeout); err != nil {
			return err
		}
		actorRole, err := actorRoleInTx(tx, membership.TenantID, actorUserID)
		if err != nil {
			return err
		}
		var existing models.Membership
		err = tenantdb.MustScoped(tx, membership.TenantID).First(&existing, "user_id = ?", membership.UserID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if membership.Role == "owner" && actorRole != "owner" {
				return apperror.ErrForbidden
			}
			now := nowUTC()
			if membership.CreatedAt.IsZero() {
				membership.CreatedAt = now
			}
			membership.UpdatedAt = now
			return tx.Create(&membership).Error
		}
		if err != nil {
			return err
		}
		if (existing.Role == "owner" || membership.Role == "owner") && actorRole != "owner" {
			return apperror.ErrForbidden
		}
		if existing.Role == "owner" && membership.Role != "owner" {
			var owners int64
			if err := tenantdb.MustScoped(tx, membership.TenantID).Model(&models.Membership{}).
				Where("role = ?", "owner").Count(&owners).Error; err != nil {
				return err
			}
			if owners <= 1 {
				return errLastOwnerDemote
			}
		}
		if err := tenantdb.MustScoped(tx, membership.TenantID).Model(&models.Membership{}).
			Where("user_id = ?", membership.UserID).
			Updates(map[string]any{"role": membership.Role, "updated_at": nowUTC()}).Error; err != nil {
			return err
		}
		if existing.Role != membership.Role {
			return revokeMemberSessions(ctx, tx, membership.TenantID, membership.UserID)
		}
		return nil
	}); err != nil {
		if errors.Is(err, apperror.ErrForbidden) || errors.Is(err, errLastOwnerDemote) {
			return err
		}
		return fmt.Errorf("save tenant member: %w", err)
	}
	return nil
}

func (s *PostgresMembershipStore) CountOwners(ctx context.Context, tenantID string) (int64, error) {
	var owners int64
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.Membership{}).
		Where("role = ?", "owner").Count(&owners).Error; err != nil {
		return 0, fmt.Errorf("count tenant owners: %w", err)
	}
	return owners, nil
}

func (s *PostgresMembershipStore) UpdateRole(ctx context.Context, tenantID, userID, role string, revokeSessions bool) error {
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := persistence.LockResourceXact(tx, "membership:"+tenantID, persistence.DefaultXactLockTimeout); err != nil {
			return err
		}
		var current models.Membership
		if err := tenantdb.MustScoped(tx, tenantID).First(&current, "user_id = ?", userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return err
		}
		if current.Role == "owner" && role != "owner" {
			var owners int64
			if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Membership{}).
				Where("role = ?", "owner").Count(&owners).Error; err != nil {
				return err
			}
			if owners <= 1 {
				return errLastOwnerDemote
			}
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Membership{}).
			Where("user_id = ?", userID).
			Updates(map[string]any{"role": role, "updated_at": nowUTC()}).Error; err != nil {
			return err
		}
		if !revokeSessions && current.Role == role {
			return nil
		}
		return revokeMemberSessions(ctx, tx, tenantID, userID)
	}); err != nil {
		if errors.Is(err, apperror.ErrNotFound) || errors.Is(err, errLastOwnerDemote) {
			return err
		}
		return fmt.Errorf("update tenant member: %w", err)
	}
	return nil
}

func (s *PostgresMembershipStore) UpdateRoleAsActor(ctx context.Context, actorUserID, tenantID, userID, role string, revokeSessions bool) error {
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := persistence.LockResourceXact(tx, "membership:"+tenantID, persistence.DefaultXactLockTimeout); err != nil {
			return err
		}
		actorRole, err := actorRoleInTx(tx, tenantID, actorUserID)
		if err != nil {
			return err
		}
		var current models.Membership
		if err := tenantdb.MustScoped(tx, tenantID).First(&current, "user_id = ?", userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return err
		}
		if (current.Role == "owner" || role == "owner") && actorRole != "owner" {
			return apperror.ErrForbidden
		}
		if current.Role == "owner" && role != "owner" {
			var owners int64
			if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Membership{}).
				Where("role = ?", "owner").Count(&owners).Error; err != nil {
				return err
			}
			if owners <= 1 {
				return errLastOwnerDemote
			}
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Membership{}).
			Where("user_id = ?", userID).
			Updates(map[string]any{"role": role, "updated_at": nowUTC()}).Error; err != nil {
			return err
		}
		if !revokeSessions && current.Role == role {
			return nil
		}
		return revokeMemberSessions(ctx, tx, tenantID, userID)
	}); err != nil {
		if errors.Is(err, apperror.ErrForbidden) || errors.Is(err, apperror.ErrNotFound) || errors.Is(err, errLastOwnerDemote) {
			return err
		}
		return fmt.Errorf("update tenant member: %w", err)
	}
	return nil
}

func (s *PostgresMembershipStore) Remove(ctx context.Context, tenantID, userID string) error {
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := persistence.LockResourceXact(tx, "membership:"+tenantID, persistence.DefaultXactLockTimeout); err != nil {
			return err
		}
		var current models.Membership
		if err := tenantdb.MustScoped(tx, tenantID).First(&current, "user_id = ?", userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return err
		}
		if current.Role == "owner" {
			var owners int64
			if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Membership{}).
				Where("role = ?", "owner").Count(&owners).Error; err != nil {
				return err
			}
			if owners <= 1 {
				return errLastOwnerRemove
			}
		}
		_, err := DeprovisionTenantMemberTx(tx, tenantID, userID, DefaultDeprovisionOptions(nowUTC()))
		return err
	}); err != nil {
		if errors.Is(err, apperror.ErrNotFound) || errors.Is(err, errLastOwnerRemove) {
			return err
		}
		return fmt.Errorf("remove tenant member: %w", err)
	}
	return nil
}

func (s *PostgresMembershipStore) RemoveAsActor(ctx context.Context, actorUserID, tenantID, userID string) error {
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := persistence.LockResourceXact(tx, "membership:"+tenantID, persistence.DefaultXactLockTimeout); err != nil {
			return err
		}
		actorRole, err := actorRoleInTx(tx, tenantID, actorUserID)
		if err != nil {
			return err
		}
		var current models.Membership
		if err := tenantdb.MustScoped(tx, tenantID).First(&current, "user_id = ?", userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return err
		}
		if current.Role == "owner" {
			if actorRole != "owner" {
				return apperror.ErrForbidden
			}
			var owners int64
			if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Membership{}).
				Where("role = ?", "owner").Count(&owners).Error; err != nil {
				return err
			}
			if owners <= 1 {
				return errLastOwnerRemove
			}
		}
		_, err = DeprovisionTenantMemberTx(tx, tenantID, userID, DefaultDeprovisionOptions(nowUTC()))
		return err
	}); err != nil {
		if errors.Is(err, apperror.ErrForbidden) || errors.Is(err, apperror.ErrNotFound) || errors.Is(err, errLastOwnerRemove) {
			return err
		}
		return fmt.Errorf("remove tenant member: %w", err)
	}
	return nil
}

// revokeMemberSessions makes a role change or removal take effect on the next
// request instead of waiting for the JWT/session to expire.
func revokeMemberSessions(ctx context.Context, tx *gorm.DB, tenantID, userID string) error {
	now := nowUTC()
	return tx.WithContext(ctx).Model(&models.AuthSession{}).
		Where("tenant_id = ? AND user_id = ? AND revoked_at IS NULL", tenantID, userID).
		Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error
}
