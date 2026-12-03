package storage

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	FriendInvitationLifetime = 7 * 24 * time.Hour
	friendInvitationReward   = 10
	friendInvitationCodeSize = 32
)

var ErrInvitationAccountErased = errors.New("invitation account erased")

type friendInvitationCode struct {
	UserID     string `gorm:"column:user_id;type:char(36);primaryKey"`
	Code       string `gorm:"column:code;type:varbinary(32);not null;uniqueIndex"`
	SigningKey []byte `gorm:"column:signing_key;type:binary(32);not null"`
}

func (friendInvitationCode) TableName() string { return "friend_invitation_codes" }

type friendInvitationAttribution struct {
	UserID        string `gorm:"column:user_id;type:char(36);primaryKey"`
	InviterUserID string `gorm:"column:inviter_user_id;type:char(36);not null;index"`
	RewardRef     string `gorm:"column:reward_ref;type:char(36);not null"`
}

func (friendInvitationAttribution) TableName() string { return "friend_invitation_attributions" }

type FriendInvitationSummary struct {
	Code              string `json:"code,omitempty"`
	SuccessfulInvites int    `json:"successful_invites"`
	RewardPoints      int    `json:"reward_points"`
}

func (s *Store) FriendInvitationSummary(ctx context.Context, userID string) (FriendInvitationSummary, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return FriendInvitationSummary{}, err
	}

	var summary FriendInvitationSummary
	db := s.db.WithContext(ctx)
	err = db.Model(&PointTransaction{}).
		Where("user_id = ? AND type = ?", uid, PointTypeEarnInvite).
		Select("COUNT(*) AS successful_invites, COALESCE(SUM(amount), 0) AS reward_points").
		Scan(&summary).Error
	if err != nil {
		return FriendInvitationSummary{}, err
	}
	var code friendInvitationCode
	err = db.Select("code").Where("user_id = ?", uid).Take(&code).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return FriendInvitationSummary{}, err
	}
	summary.Code = code.Code
	return summary, nil
}

func (s *Store) IssueFriendInvitationCode(ctx context.Context, userID string) (string, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return "", err
	}

	var invitation friendInvitationCode
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		fence, err := lockAccountWrites(tx, uid)
		if err != nil {
			return err
		}
		if fence.Erased {
			return ErrInvitationAccountErased
		}
		err = tx.Select("code").Where("user_id = ?", uid).Take(&invitation).Error
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		var code [24]byte
		var key [32]byte
		rand.Read(code[:])
		rand.Read(key[:])
		invitation = friendInvitationCode{UserID: uid, Code: base64.RawURLEncoding.EncodeToString(code[:]), SigningKey: key[:]}
		return tx.Create(&invitation).Error
	})
	return invitation.Code, err
}

func (s *Store) findFriendInvitationCode(ctx context.Context, code string) (friendInvitationCode, error) {
	var invitation friendInvitationCode
	if len(code) != friendInvitationCodeSize {
		return invitation, nil
	}
	err := s.db.WithContext(ctx).Where("code = ?", code).Take(&invitation).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return invitation, nil
	}
	return invitation, err
}

func (s *Store) ValidateFriendInvitation(ctx context.Context, code string) (bool, error) {
	invitation, err := s.findFriendInvitationCode(ctx, code)
	return invitation.UserID != "", err
}

func (s *Store) AcceptFriendInvitation(ctx context.Context, code string, now time.Time) (string, time.Time, error) {
	invitation, err := s.findFriendInvitationCode(ctx, code)
	if err != nil || invitation.UserID == "" {
		return "", time.Time{}, err
	}

	issuedAt := now.UTC().Truncate(time.Microsecond)
	payload := invitation.Code + "." + strconv.FormatInt(issuedAt.UnixMicro(), 10)
	signature := base64.RawURLEncoding.EncodeToString(friendInvitationSignature(invitation.SigningKey, payload))
	return payload + "." + signature, issuedAt.Add(FriendInvitationLifetime), nil
}

func friendInvitationSignature(key []byte, payload string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	return mac.Sum(nil)
}

func (s *Store) registrationInviter(ctx context.Context, receipt RegistrationReceipt) (string, error) {
	code, rest, ok := strings.Cut(receipt.InvitationToken, ".")
	if !ok || len(code) != friendInvitationCodeSize {
		return "", nil
	}
	issueTime, signature, ok := strings.Cut(rest, ".")
	if !ok || len(signature) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return "", nil
	}
	micros, timeErr := strconv.ParseInt(issueTime, 10, 64)
	tag, tagErr := base64.RawURLEncoding.DecodeString(signature)
	if timeErr != nil || tagErr != nil {
		return "", nil
	}
	issuedAt := time.UnixMicro(micros)
	if receipt.RegisteredAt.Before(issuedAt) || !receipt.RegisteredAt.Before(issuedAt.Add(FriendInvitationLifetime)) {
		return "", nil
	}

	invitation, err := s.findFriendInvitationCode(ctx, code)
	if err != nil || invitation.UserID == "" || invitation.UserID == receipt.UserID {
		return "", err
	}
	if !hmac.Equal(tag, friendInvitationSignature(invitation.SigningKey, code+"."+issueTime)) {
		return "", nil
	}
	return invitation.UserID, nil
}

func settleFriendInvitation(tx *gorm.DB, userID, inviterID string, registeredAt, now time.Time) error {
	attribution := friendInvitationAttribution{
		UserID: userID, InviterUserID: inviterID, RewardRef: uuid.NewString(),
	}
	if err := tx.Create(&attribution).Error; err != nil {
		return err
	}
	remark := "邀请好友奖励"
	ledger := PointTransaction{
		ID: uuid.NewString(), UserID: inviterID, Type: PointTypeEarnInvite, Amount: friendInvitationReward,
		Ref: attribution.RewardRef, Remark: &remark, CreatedAt: registeredAt,
	}
	if err := tx.Create(&ledger).Error; err != nil {
		return err
	}
	return addPointBalance(tx, inviterID, friendInvitationReward, now)
}
