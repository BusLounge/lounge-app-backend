package handlers_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/smarttransit/sms-auth-backend/internal/config"
	"github.com/smarttransit/sms-auth-backend/internal/database"
	"github.com/smarttransit/sms-auth-backend/internal/handlers"
	"github.com/smarttransit/sms-auth-backend/internal/middleware"
	"github.com/smarttransit/sms-auth-backend/internal/services"
	"github.com/smarttransit/sms-auth-backend/pkg/jwt"
	"github.com/smarttransit/sms-auth-backend/pkg/validator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockSMSGateway struct {
	txID       int64
	sendOTPErr error
	calls      int
}

func (m *mockSMSGateway) SendOTP(phone, otp, appType string) (int64, error) {
	m.calls++
	if m.sendOTPErr != nil {
		return 0, m.sendOTPErr
	}
	return m.txID, nil
}

func (m *mockSMSGateway) SendMessage(phone, message string) (int64, error) {
	return m.txID, nil
}

func (m *mockSMSGateway) GetName() string {
	return "mock-sms"
}

type authTestEnv struct {
	db              *sqlx.DB
	mock            sqlmock.Sqlmock
	handler         *handlers.AuthHandler
	jwtService      *jwt.Service
	smsGateway      *mockSMSGateway
	loungeOwnerRepo *database.LoungeOwnerRepository
	loungeStaffRepo *database.LoungeStaffRepository
}

func setupAuthTestEnv(t *testing.T, cfg *config.Config) *authTestEnv {
	mockDB, mock, err := sqlmock.New()
	require.NoError(t, err)

	sqlxDB := sqlx.NewDb(mockDB, "sqlmock")
	postgresDB := &database.PostgresDB{DB: sqlxDB}

	if cfg == nil {
		cfg = &config.Config{
			SMS: config.SMSConfig{
				Mode: "dev",
			},
		}
	}

	jwtService := jwt.NewService("test-secret-key-32-chars-minimum", "test-refresh-secret-32-chars-min", time.Hour, 7*24*time.Hour)
	otpService := services.NewOTPService(postgresDB)
	phoneValidator := validator.NewPhoneValidator()
	rateLimitService := services.NewRateLimitService(postgresDB)
	auditService := services.NewAuditService(postgresDB)

	userRepo := database.NewUserRepository(postgresDB)
	passengerRepo := database.NewPassengerRepository(postgresDB)
	refreshTokenRepo := database.NewRefreshTokenRepository(postgresDB)
	userSessionRepo := database.NewUserSessionRepository(postgresDB)
	loungeRepo := database.NewLoungeRepository(sqlxDB)
	loungeOwnerRepo := database.NewLoungeOwnerRepository(sqlxDB)
	loungeStaffRepo := database.NewLoungeStaffRepository(sqlxDB)
	notificationService := services.NewNotificationService(nil, userSessionRepo, loungeRepo, loungeOwnerRepo)
	smsGW := &mockSMSGateway{txID: 12345}

	handler := handlers.NewAuthHandler(
		jwtService,
		otpService,
		phoneValidator,
		rateLimitService,
		auditService,
		notificationService,
		userRepo,
		passengerRepo,
		refreshTokenRepo,
		userSessionRepo,
		smsGW,
		cfg,
		loungeRepo,
	)

	return &authTestEnv{
		db:              sqlxDB,
		mock:            mock,
		handler:         handler,
		jwtService:      jwtService,
		smsGateway:      smsGW,
		loungeOwnerRepo: loungeOwnerRepo,
		loungeStaffRepo: loungeStaffRepo,
	}
}

func otpRecordRows(phone, otpCode string, expiresAt time.Time, verified bool, attempts int) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "phone", "otp_code", "purpose", "created_at", "expires_at",
		"verified", "verified_at", "attempts", "max_attempts", "ip_address", "user_agent",
	}).AddRow(
		1, phone, otpCode, "login", time.Now().Add(-time.Minute), expiresAt,
		verified, nil, attempts, services.MaxOTPAttempts, "127.0.0.1", "test-agent",
	)
}

func mockValidOTPValidation(mock sqlmock.Sqlmock, phone, otpCode string) {
	expiresAt := time.Now().Add(5 * time.Minute)
	// GetRemainingAttempts
	mock.ExpectQuery(`SELECT id, phone, otp_code`).
		WithArgs(phone).
		WillReturnRows(otpRecordRows(phone, otpCode, expiresAt, false, 0))
	// ValidateOTP -> getOTPRecord
	mock.ExpectQuery(`SELECT id, phone, otp_code`).
		WithArgs(phone).
		WillReturnRows(otpRecordRows(phone, otpCode, expiresAt, false, 0))
	// ValidateOTP -> incrementAttempts
	mock.ExpectExec(`(?s)UPDATE otp_verifications.*SET attempts = attempts \+ 1`).
		WithArgs(phone).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// ValidateOTP -> markAsVerified
	mock.ExpectExec(`(?s)UPDATE otp_verifications.*SET verified = true`).
		WithArgs(sqlmock.AnyArg(), phone).
		WillReturnResult(sqlmock.NewResult(0, 1))
}

func userRows(userID uuid.UUID, phone string, roles string, status string, profileCompleted bool) *sqlmock.Rows {
	now := time.Now()
	return sqlmock.NewRows([]string{
		"id", "phone", "email", "first_name", "last_name", "nic",
		"date_of_birth", "address", "city", "postal_code", "roles",
		"profile_photo_url", "profile_completed", "status",
		"phone_verified", "email_verified", "last_login_at",
		"metadata", "created_at", "updated_at",
	}).AddRow(
		userID, phone, nil, nil, nil, nil,
		nil, nil, nil, nil, []byte(roles),
		nil, profileCompleted, status,
		true, false, nil,
		nil, now, now,
	)
}

func newJSONContext(method, path string, body interface{}) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	var buf bytes.Buffer
	if body != nil {
		if raw, ok := body.(string); ok {
			buf.WriteString(raw)
		} else {
			_ = json.NewEncoder(&buf).Encode(body)
		}
	}
	req, _ := http.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.1:1234"
	c.Request = req
	return c, w
}

// TC-AUTH-001: Valid Sri Lankan phone sends OTP in dev/prod mode and records non-blocking otp_master tracking.
func TestSendOTP_DevAndProd_NonBlockingOTPMaster(t *testing.T) {
	t.Run("Dev mode with lounge_owner ignores otp_master insert error", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()

		phone := "0771234567"

		// Rate limit checks (phone + ip)
		env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
			WithArgs(phone, "phone", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(0, time.Now()))
		env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
			WithArgs(sqlmock.AnyArg(), "ip", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(0, time.Now()))

		// GenerateOTPForApp: invalidate + insert otp_verifications + failing otp_master insert (non-blocking)
		env.mock.ExpectExec(`(?s)UPDATE otp_verifications.*SET verified = true`).
			WithArgs(phone).
			WillReturnResult(sqlmock.NewResult(0, 0))
		env.mock.ExpectExec(`INSERT INTO otp_verifications`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO otp_master`).
			WillReturnError(errors.New("otp_master table unavailable"))

		// RecordOTPRequest (phone + ip)
		env.mock.ExpectExec(`INSERT INTO otp_rate_limits`).
			WithArgs(phone, "phone").
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO otp_rate_limits`).
			WithArgs(sqlmock.AnyArg(), "ip").
			WillReturnResult(sqlmock.NewResult(1, 1))

		// Audit log + GetOTPExpiry
		env.mock.ExpectExec(`INSERT INTO audit_logs`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).
			WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", time.Now().Add(5*time.Minute), false, 0))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/send-otp", handlers.SendOTPRequest{
			Phone:   phone,
			AppType: "lounge_owner",
		})
		env.handler.SendOTP(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var resp map[string]interface{}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, phone, resp["phone"])
		assert.Equal(t, "development", resp["mode"])
		assert.NotEmpty(t, resp["otp"])
		assert.Equal(t, 0, env.smsGateway.calls)
		assert.NoError(t, env.mock.ExpectationsWereMet())
	})

	t.Run("Production mode sends SMS and omits OTP from response", func(t *testing.T) {
		cfg := &config.Config{
			SMS: config.SMSConfig{
				Mode:   "production",
				Method: "url",
				ESMSQK: "test-esmsqk-key",
				Mask:   "SmartTransit",
			},
		}
		env := setupAuthTestEnv(t, cfg)
		defer env.db.Close()

		phone := "0771234567"

		env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
			WithArgs(phone, "phone", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(0, time.Now()))
		env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
			WithArgs(sqlmock.AnyArg(), "ip", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(0, time.Now()))
		env.mock.ExpectExec(`(?s)UPDATE otp_verifications.*SET verified = true`).
			WithArgs(phone).
			WillReturnResult(sqlmock.NewResult(0, 0))
		env.mock.ExpectExec(`INSERT INTO otp_verifications`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO otp_master`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO otp_rate_limits`).
			WithArgs(phone, "phone").
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO otp_rate_limits`).
			WithArgs(sqlmock.AnyArg(), "ip").
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).
			WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", time.Now().Add(5*time.Minute), false, 0))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/send-otp", handlers.SendOTPRequest{
			Phone:   phone,
			AppType: "lounge_staff",
		})
		env.handler.SendOTP(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var resp map[string]interface{}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "production", resp["mode"])
		assert.Nil(t, resp["otp"])
		assert.Equal(t, 1, env.smsGateway.calls)
		assert.NoError(t, env.mock.ExpectationsWereMet())
	})
}

// TC-AUTH-002: Invalid phone format or missing body returns 400.
func TestSendOTP_InvalidInput(t *testing.T) {
	env := setupAuthTestEnv(t, nil)
	defer env.db.Close()

	t.Run("Missing body returns 400", func(t *testing.T) {
		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/send-otp", "{}")
		env.handler.SendOTP(c)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("Invalid phone format returns 400", func(t *testing.T) {
		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/send-otp", handlers.SendOTPRequest{
			Phone: "12345",
		})
		env.handler.SendOTP(c)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		var resp handlers.ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "invalid_phone", resp.Error)
	})
}

// TC-AUTH-003: Exceeded phone or IP rate limit returns 429.
func TestSendOTP_RateLimitExceeded(t *testing.T) {
	t.Run("Phone rate limit exceeded returns 429", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		phone := "0771234567"

		env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
			WithArgs(phone, "phone", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(3, time.Now()))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).
			WillReturnResult(sqlmock.NewResult(1, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/send-otp", handlers.SendOTPRequest{Phone: phone})
		env.handler.SendOTP(c)

		assert.Equal(t, http.StatusTooManyRequests, w.Code)
		assert.NoError(t, env.mock.ExpectationsWereMet())
	})

	t.Run("IP rate limit exceeded returns 429", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		phone := "0771234567"

		env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
			WithArgs(phone, "phone", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(0, time.Now()))
		env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
			WithArgs(sqlmock.AnyArg(), "ip", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(10, time.Now()))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).
			WillReturnResult(sqlmock.NewResult(1, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/send-otp", handlers.SendOTPRequest{Phone: phone})
		env.handler.SendOTP(c)

		assert.Equal(t, http.StatusTooManyRequests, w.Code)
		assert.NoError(t, env.mock.ExpectationsWereMet())
	})
}

// TC-AUTH-004: SMS gateway failure in production mode returns 500 and logs audit event.
func TestSendOTP_SMSGatewayFailureInProduction(t *testing.T) {
	cfg := &config.Config{
		SMS: config.SMSConfig{
			Mode:   "production",
			Method: "url",
			ESMSQK: "test-esmsqk-key",
			Mask:   "SmartTransit",
		},
	}
	env := setupAuthTestEnv(t, cfg)
	defer env.db.Close()
	env.smsGateway.sendOTPErr = errors.New("dialog gateway timeout")

	phone := "0771234567"

	env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
		WithArgs(phone, "phone", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(0, time.Now()))
	env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
		WithArgs(sqlmock.AnyArg(), "ip", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(0, time.Now()))
	env.mock.ExpectExec(`(?s)UPDATE otp_verifications.*SET verified = true`).
		WithArgs(phone).
		WillReturnResult(sqlmock.NewResult(0, 0))
	env.mock.ExpectExec(`INSERT INTO otp_verifications`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO otp_rate_limits`).
		WithArgs(phone, "phone").
		WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO otp_rate_limits`).
		WithArgs(sqlmock.AnyArg(), "ip").
		WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO audit_logs`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectQuery(`SELECT id, phone, otp_code`).
		WithArgs(phone).
		WillReturnRows(otpRecordRows(phone, "123456", time.Now().Add(5*time.Minute), false, 0))

	c, w := newJSONContext(http.MethodPost, "/api/v1/auth/send-otp", handlers.SendOTPRequest{
		Phone:   phone,
		AppType: "passenger",
	})
	env.handler.SendOTP(c)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	var resp map[string]interface{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "sms_send_failed", resp["error"])
	assert.Equal(t, 1, env.smsGateway.calls)
	assert.NoError(t, env.mock.ExpectationsWereMet())
}

// TC-AUTH-005: Valid OTP for new passenger creates user, session, access/refresh tokens, and returns 200.
func TestVerifyOTP_NewPassenger_Success(t *testing.T) {
	env := setupAuthTestEnv(t, nil)
	defer env.db.Close()

	phone := "0771234567"
	otpCode := "123456"

	mockValidOTPValidation(env.mock, phone, otpCode)

	// GetOrCreateUser -> user not found -> CreateUser
	env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE phone`).
		WithArgs(phone).
		WillReturnError(sql.ErrNoRows)
	env.mock.ExpectExec(`INSERT INTO users`).
		WillReturnResult(sqlmock.NewResult(1, 1))

	// GetOrCreatePassenger -> not found -> CreatePassenger
	env.mock.ExpectQuery(`SELECT (.+) FROM passengers WHERE user_id`).
		WillReturnError(sql.ErrNoRows)
	env.mock.ExpectExec(`INSERT INTO passengers`).
		WillReturnResult(sqlmock.NewResult(1, 1))

	// IsPassengerProfileComplete
	env.mock.ExpectQuery(`SELECT profile_completed FROM passengers WHERE user_id`).
		WillReturnRows(sqlmock.NewRows([]string{"profile_completed"}).AddRow(false))

	// StoreRefreshToken + Audit (OTP verification + Login) + CreateOrUpdateSession
	env.mock.ExpectExec(`INSERT INTO refresh_tokens`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO audit_logs`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO audit_logs`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectQuery(`SELECT (.+) FROM user_sessions WHERE user_id`).
		WillReturnError(sql.ErrNoRows)
	env.mock.ExpectQuery(`INSERT INTO user_sessions`).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "device_id", "device_type", "device_model", "app_version", "os_version",
			"fcm_token", "ip_address", "location_permission", "notification_permission",
			"last_activity_at", "is_active", "created_at", "updated_at",
		}).AddRow(
			uuid.New(), uuid.New(), "device-123", "android", nil, nil, nil,
			nil, "192.0.2.1", false, false,
			time.Now(), true, time.Now(), time.Now(),
		))

	c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp", handlers.VerifyOTPRequest{
		Phone: phone,
		OTP:   otpCode,
	})
	c.Request.Header.Set("X-Device-ID", "device-123")
	c.Request.Header.Set("X-Device-Type", "android")

	env.handler.VerifyOTP(c)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp handlers.VerifyOTPResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.NotEmpty(t, resp.AccessToken)
	assert.NotEmpty(t, resp.RefreshToken)
	assert.True(t, resp.IsNewUser)
	assert.Equal(t, []string{"passenger"}, resp.Roles)
	assert.NoError(t, env.mock.ExpectationsWereMet())
}

// TC-AUTH-006: Wrong, expired, already-used, or max-attempts-exceeded OTP returns 400/429/404.
func TestVerifyOTP_InvalidOTPCases(t *testing.T) {
	phone := "0771234567"

	t.Run("Wrong OTP returns 400 otp_invalid", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		expiresAt := time.Now().Add(5 * time.Minute)

		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiresAt, false, 0))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiresAt, false, 0))
		env.mock.ExpectExec(`(?s)UPDATE otp_verifications.*SET attempts = attempts \+ 1`).WithArgs(phone).
			WillReturnResult(sqlmock.NewResult(0, 1))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiresAt, false, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp", handlers.VerifyOTPRequest{Phone: phone, OTP: "000000"})
		env.handler.VerifyOTP(c)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("Expired OTP returns 400 otp_expired", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		expiredAt := time.Now().Add(-1 * time.Minute)

		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiredAt, false, 0))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiredAt, false, 0))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).
			WillReturnResult(sqlmock.NewResult(1, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp", handlers.VerifyOTPRequest{Phone: phone, OTP: "123456"})
		env.handler.VerifyOTP(c)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		var resp handlers.ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "otp_expired", resp.Error)
	})

	t.Run("Already-used OTP returns 400 otp_already_used", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		expiresAt := time.Now().Add(5 * time.Minute)

		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiresAt, true, 0))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiresAt, true, 0))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).
			WillReturnResult(sqlmock.NewResult(1, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp", handlers.VerifyOTPRequest{Phone: phone, OTP: "123456"})
		env.handler.VerifyOTP(c)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		var resp handlers.ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "otp_already_used", resp.Error)
	})

	t.Run("Max attempts exceeded returns 429", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		expiresAt := time.Now().Add(5 * time.Minute)

		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiresAt, false, services.MaxOTPAttempts))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiresAt, false, services.MaxOTPAttempts))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).
			WillReturnResult(sqlmock.NewResult(1, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp", handlers.VerifyOTPRequest{Phone: phone, OTP: "123456"})
		env.handler.VerifyOTP(c)
		assert.Equal(t, http.StatusTooManyRequests, w.Code)
	})
}

// TC-AUTH-007: VerifyOTP with suspended user account.
// Note: Current VerifyOTP implementation does not filter by user.Status and returns 200.
func TestVerifyOTP_InactiveOrSuspendedUser(t *testing.T) {
	env := setupAuthTestEnv(t, nil)
	defer env.db.Close()

	phone := "0771234567"
	userID := uuid.New()
	mockValidOTPValidation(env.mock, phone, "123456")

	env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE phone`).
		WithArgs(phone).
		WillReturnRows(userRows(userID, phone, `{"passenger"}`, "suspended", false))
	env.mock.ExpectQuery(`SELECT (.+) FROM passengers WHERE user_id`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "profile_completed"}).AddRow(uuid.New(), userID, false))
	env.mock.ExpectQuery(`SELECT profile_completed FROM passengers WHERE user_id`).
		WillReturnRows(sqlmock.NewRows([]string{"profile_completed"}).AddRow(false))
	env.mock.ExpectExec(`INSERT INTO refresh_tokens`).WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))

	c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp", handlers.VerifyOTPRequest{
		Phone: phone,
		OTP:   "123456",
	})
	env.handler.VerifyOTP(c)

	assert.Equal(t, http.StatusOK, w.Code)
}

// TC-AUTH-008: VerifyOTPGeneric verifies OTP and issues tokens without assigning a passenger role.
func TestVerifyOTPGeneric_Success(t *testing.T) {
	env := setupAuthTestEnv(t, nil)
	defer env.db.Close()

	phone := "0771234567"
	mockValidOTPValidation(env.mock, phone, "123456")

	env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE phone`).
		WithArgs(phone).
		WillReturnError(sql.ErrNoRows)
	env.mock.ExpectExec(`INSERT INTO users`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO refresh_tokens`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO audit_logs`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO audit_logs`).
		WillReturnResult(sqlmock.NewResult(1, 1))

	c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp-generic", handlers.VerifyOTPRequest{
		Phone: phone,
		OTP:   "123456",
	})
	env.handler.VerifyOTPGeneric(c)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp handlers.VerifyOTPResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.True(t, resp.IsNewUser)
	assert.Empty(t, resp.Roles)
	assert.NotEmpty(t, resp.AccessToken)
	assert.NoError(t, env.mock.ExpectationsWereMet())
}

// TC-AUTH-009: VerifyOTPStaff returns staff status/tokens and rejects invalid code.
func TestVerifyOTPStaff(t *testing.T) {
	phone := "0771234567"

	t.Run("Valid OTP for new staff user creates user without role", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()

		mockValidOTPValidation(env.mock, phone, "123456")
		env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE phone`).
			WithArgs(phone).
			WillReturnError(sql.ErrNoRows)
		env.mock.ExpectExec(`INSERT INTO users`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO refresh_tokens`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).
			WillReturnResult(sqlmock.NewResult(1, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp-staff", handlers.VerifyOTPRequest{
			Phone: phone,
			OTP:   "123456",
		})
		env.handler.VerifyOTPStaff(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var resp handlers.VerifyOTPResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.True(t, resp.IsNewUser)
		assert.Empty(t, resp.Roles)
		assert.NotEmpty(t, resp.AccessToken)
	})

	t.Run("Invalid OTP code returns 400", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		expiresAt := time.Now().Add(5 * time.Minute)

		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiresAt, false, 0))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiresAt, false, 0))
		env.mock.ExpectExec(`(?s)UPDATE otp_verifications.*SET attempts = attempts \+ 1`).WithArgs(phone).
			WillReturnResult(sqlmock.NewResult(0, 1))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", expiresAt, false, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp-staff", handlers.VerifyOTPRequest{
			Phone: phone,
			OTP:   "999999",
		})
		env.handler.VerifyOTPStaff(c)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}

// TC-AUTH-010: VerifyOTPLoungeOwner creates/loads lounge_owner profile and returns registration status.
func TestVerifyOTPLoungeOwner_Success(t *testing.T) {
	env := setupAuthTestEnv(t, nil)
	defer env.db.Close()

	phone := "0771234567"
	userID := uuid.New()
	ownerID := uuid.New()
	now := time.Now()

	mockValidOTPValidation(env.mock, phone, "123456")

	env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE phone`).
		WithArgs(phone).
		WillReturnRows(userRows(userID, phone, `{"lounge_owner"}`, "active", false))

	// GetLoungeOwnerByUserID -> not found -> CreateLoungeOwner
	env.mock.ExpectQuery(`SELECT (.+) FROM lounge_owners WHERE user_id`).
		WithArgs(userID).
		WillReturnError(sql.ErrNoRows)
	env.mock.ExpectQuery(`INSERT INTO lounge_owners`).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "created_at", "updated_at",
		}).AddRow(ownerID, now, now))

	env.mock.ExpectExec(`INSERT INTO refresh_tokens`).WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))

	c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp-lounge-owner", handlers.VerifyOTPRequest{
		Phone: phone,
		OTP:   "123456",
	})
	env.handler.VerifyOTPLoungeOwner(c, env.loungeOwnerRepo)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp handlers.VerifyOTPResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "phone_verified", resp.RegistrationStep)
	assert.Equal(t, "pending", resp.VerificationStatus)
	assert.Contains(t, resp.Roles, "lounge_owner")
	assert.NoError(t, env.mock.ExpectationsWereMet())
}

// TC-AUTH-011: VerifyOTPLoungeStaff handles new/unregistered staff and links lounge_staff role.
func TestVerifyOTPLoungeStaff_Success(t *testing.T) {
	env := setupAuthTestEnv(t, nil)
	defer env.db.Close()

	phone := "0771234567"
	loungeID := uuid.New()
	ownerID := uuid.New()
	now := time.Now()

	mockValidOTPValidation(env.mock, phone, "123456")

	// GetLoungeByID -> approved lounge
	env.mock.ExpectQuery(`SELECT (.+) FROM lounges WHERE id`).
		WithArgs(loungeID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "lounge_owner_id", "lounge_name", "status", "created_at", "updated_at",
		}).AddRow(loungeID, ownerID, "Test Lounge", "approved", now, now))

	// GetUserByPhone -> not found -> CreateUserWithFullData
	env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE phone`).
		WithArgs(phone).
		WillReturnError(sql.ErrNoRows)
	env.mock.ExpectExec(`INSERT INTO users`).
		WillReturnResult(sqlmock.NewResult(1, 1))

	// AddStaffToLoungeWithCompleteData (INSERT RETURNING id, created_at, updated_at)
	env.mock.ExpectQuery(`INSERT INTO lounge_staff`).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "created_at", "updated_at",
		}).AddRow(uuid.New(), now, now))

	env.mock.ExpectExec(`INSERT INTO refresh_tokens`).WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))
	env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))

	c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp-lounge-staff", handlers.VerifyOTPLoungeStaffRequest{
		Phone:     phone,
		OTP:       "123456",
		LoungeID:  loungeID.String(),
		FullName:  "Staff One",
		NicNumber: "199512345678",
		Email:     "staff@example.com",
	})
	env.handler.VerifyOTPLoungeStaff(c, env.loungeStaffRepo)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp handlers.VerifyOTPResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.True(t, resp.IsNewUser)
	assert.Contains(t, resp.Roles, "lounge_staff")
}

// TC-AUTH-012: VerifyOTPLoungeStaffRegistered returns 404 when not registered, and 200 when valid.
func TestVerifyOTPLoungeStaffRegistered(t *testing.T) {
	phone := "0771234567"

	t.Run("User not registered returns 404", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()

		mockValidOTPValidation(env.mock, phone, "123456")
		env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE phone`).
			WithArgs(phone).
			WillReturnError(sql.ErrNoRows)

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp-lounge-staff-registered", handlers.VerifyOTPLoungeStaffRegisteredRequest{
			Phone: phone,
			OTP:   "123456",
		})
		env.handler.VerifyOTPLoungeStaffRegistered(c, env.loungeStaffRepo)

		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.NoError(t, env.mock.ExpectationsWereMet())
	})

	t.Run("Valid registered staff returns 200 with staff payload", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()

		userID := uuid.New()
		loungeID := uuid.New()
		now := time.Now()

		mockValidOTPValidation(env.mock, phone, "123456")
		env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE phone`).
			WithArgs(phone).
			WillReturnRows(userRows(userID, phone, `{"lounge_staff"}`, "active", true))
		env.mock.ExpectQuery(`SELECT (.+) FROM lounge_staff WHERE user_id`).
			WithArgs(userID).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "lounge_id", "user_id", "full_name", "nic_number", "email",
				"profile_completed", "employment_status", "approval_status", "created_at", "updated_at",
			}).AddRow(uuid.New(), loungeID, userID, "Staff Two", "199612345678", "s2@example.com", true, "active", "approved", now, now))

		env.mock.ExpectExec(`INSERT INTO refresh_tokens`).WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/verify-otp-lounge-staff-registered", handlers.VerifyOTPLoungeStaffRegisteredRequest{
			Phone: phone,
			OTP:   "123456",
		})
		env.handler.VerifyOTPLoungeStaffRegistered(c, env.loungeStaffRepo)

		assert.Equal(t, http.StatusOK, w.Code)
		var resp handlers.VerifyOTPLoungeStaffRegisteredResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "approved", resp.ApprovalStatus)
		assert.Equal(t, "active", resp.EmploymentStatus)
		assert.NotNil(t, resp.Staff)
	})
}

// TC-AUTH-013: GET /api/v1/auth/otp-status/:phone returns stats or handles missing/invalid phone.
func TestGetOTPStatus(t *testing.T) {
	t.Run("Active OTP returns stats", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		phone := "0771234567"

		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).
			WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", time.Now().Add(4*time.Minute), false, 1))

		c, w := newJSONContext(http.MethodGet, "/api/v1/auth/otp-status/"+phone, nil)
		c.Params = gin.Params{{Key: "phone", Value: phone}}
		env.handler.GetOTPStatus(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var resp map[string]interface{}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, true, resp["has_active_otp"])
		assert.Equal(t, float64(services.MaxOTPAttempts-1), resp["attempts_remaining"])
	})

	t.Run("Missing OTP returns has_active_otp false", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		phone := "0771234567"

		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).
			WithArgs(phone).
			WillReturnError(sql.ErrNoRows)

		c, w := newJSONContext(http.MethodGet, "/api/v1/auth/otp-status/"+phone, nil)
		c.Params = gin.Params{{Key: "phone", Value: phone}}
		env.handler.GetOTPStatus(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var resp map[string]interface{}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, false, resp["has_active_otp"])
	})

	t.Run("Invalid phone returns 400", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()

		c, w := newJSONContext(http.MethodGet, "/api/v1/auth/otp-status/invalid", nil)
		c.Params = gin.Params{{Key: "phone", Value: "invalid"}}
		env.handler.GetOTPStatus(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}

// TC-AUTH-014: SendCurrentPhoneOTP & VerifyCurrentPhoneOTP.
func TestChangePhone_CurrentPhoneOTP(t *testing.T) {
	t.Run("Unauthenticated request returns 401", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/change-phone/send-current-otp", nil)
		env.handler.SendCurrentPhoneOTP(c)
		assert.Equal(t, http.StatusUnauthorized, w.Code)

		c2, w2 := newJSONContext(http.MethodPost, "/api/v1/auth/change-phone/verify-current", handlers.VerifyCurrentPhoneOTPRequest{OTP: "123456"})
		env.handler.VerifyCurrentPhoneOTP(c2)
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})

	t.Run("Send and verify current phone OTP succeeds", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		userID := uuid.New()
		phone := "0771234567"

		// SendCurrentPhoneOTP
		env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE id`).
			WithArgs(userID).
			WillReturnRows(userRows(userID, phone, `{"lounge_owner"}`, "active", true))
		env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
			WithArgs(phone, "phone", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(0, time.Now()))
		env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
			WithArgs(sqlmock.AnyArg(), "ip", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(0, time.Now()))
		env.mock.ExpectExec(`(?s)UPDATE otp_verifications.*SET verified = true`).WithArgs(phone).
			WillReturnResult(sqlmock.NewResult(0, 0))
		env.mock.ExpectExec(`INSERT INTO otp_verifications`).WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO otp_master`).WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO otp_rate_limits`).WithArgs(phone, "phone").WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO otp_rate_limits`).WithArgs(sqlmock.AnyArg(), "ip").WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(phone).
			WillReturnRows(otpRecordRows(phone, "123456", time.Now().Add(5*time.Minute), false, 0))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/change-phone/send-current-otp", nil)
		c.Set(middleware.UserContextKey, middleware.UserContext{UserID: userID, Phone: phone})
		env.handler.SendCurrentPhoneOTP(c)
		assert.Equal(t, http.StatusOK, w.Code)

		// VerifyCurrentPhoneOTP
		env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE id`).
			WithArgs(userID).
			WillReturnRows(userRows(userID, phone, `{"lounge_owner"}`, "active", true))
		mockValidOTPValidation(env.mock, phone, "123456")
		env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))

		c2, w2 := newJSONContext(http.MethodPost, "/api/v1/auth/change-phone/verify-current", handlers.VerifyCurrentPhoneOTPRequest{OTP: "123456"})
		c2.Set(middleware.UserContextKey, middleware.UserContext{UserID: userID, Phone: phone})
		env.handler.VerifyCurrentPhoneOTP(c2)
		assert.Equal(t, http.StatusOK, w2.Code)
	})
}

// TC-AUTH-015: SendChangePhoneOTP sends OTP to new phone and rejects 409 if taken by another user.
func TestSendChangePhoneOTP(t *testing.T) {
	t.Run("Returns 409 if new phone belongs to another user", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		userID := uuid.New()
		otherUserID := uuid.New()
		newPhone := "0779998888"

		env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE phone`).
			WithArgs(newPhone).
			WillReturnRows(userRows(otherUserID, newPhone, `{"passenger"}`, "active", true))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/change-phone/send-otp", handlers.ChangePhoneSendOTPRequest{NewPhone: newPhone})
		c.Set(middleware.UserContextKey, middleware.UserContext{UserID: userID, Phone: "0771234567"})
		env.handler.SendChangePhoneOTP(c)

		assert.Equal(t, http.StatusConflict, w.Code)
		assert.NoError(t, env.mock.ExpectationsWereMet())
	})

	t.Run("Sends OTP to available new phone", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		userID := uuid.New()
		newPhone := "0779998888"

		env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE phone`).WithArgs(newPhone).WillReturnError(sql.ErrNoRows)
		env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
			WithArgs(newPhone, "phone", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(0, time.Now()))
		env.mock.ExpectQuery(`SELECT COUNT\(\*\), COALESCE\(MAX\(created_at\), NOW\(\)\) FROM otp_rate_limits`).
			WithArgs(sqlmock.AnyArg(), "ip", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"count", "max"}).AddRow(0, time.Now()))
		env.mock.ExpectExec(`(?s)UPDATE otp_verifications.*SET verified = true`).WithArgs(newPhone).WillReturnResult(sqlmock.NewResult(0, 0))
		env.mock.ExpectExec(`INSERT INTO otp_verifications`).WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO otp_master`).WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO otp_rate_limits`).WithArgs(newPhone, "phone").WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO otp_rate_limits`).WithArgs(sqlmock.AnyArg(), "ip").WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(newPhone).
			WillReturnRows(otpRecordRows(newPhone, "123456", time.Now().Add(5*time.Minute), false, 0))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/change-phone/send-otp", handlers.ChangePhoneSendOTPRequest{NewPhone: newPhone})
		c.Set(middleware.UserContextKey, middleware.UserContext{UserID: userID, Phone: "0771234567"})
		env.handler.SendChangePhoneOTP(c)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.NoError(t, env.mock.ExpectationsWereMet())
	})
}

// TC-AUTH-016: VerifyAndChangePhone updates phone on valid OTP and rejects invalid OTP.
func TestVerifyAndChangePhone(t *testing.T) {
	t.Run("Updates phone on valid OTP", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		userID := uuid.New()
		newPhone := "0779998888"

		mockValidOTPValidation(env.mock, newPhone, "123456")
		env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE phone`).WithArgs(newPhone).WillReturnError(sql.ErrNoRows)
		env.mock.ExpectExec(`UPDATE users SET phone`).
			WithArgs(newPhone, sqlmock.AnyArg(), userID).
			WillReturnResult(sqlmock.NewResult(0, 1))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/change-phone/verify", handlers.ChangePhoneVerifyRequest{
			NewPhone: newPhone,
			OTP:      "123456",
		})
		c.Set(middleware.UserContextKey, middleware.UserContext{UserID: userID, Phone: "0771234567"})
		env.handler.VerifyAndChangePhone(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var resp map[string]interface{}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, newPhone, resp["new_phone"])
		assert.NoError(t, env.mock.ExpectationsWereMet())
	})

	t.Run("Rejects invalid OTP with 400", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		userID := uuid.New()
		newPhone := "0779998888"
		expiresAt := time.Now().Add(5 * time.Minute)

		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(newPhone).
			WillReturnRows(otpRecordRows(newPhone, "123456", expiresAt, false, 0))
		env.mock.ExpectQuery(`SELECT id, phone, otp_code`).WithArgs(newPhone).
			WillReturnRows(otpRecordRows(newPhone, "123456", expiresAt, false, 0))
		env.mock.ExpectExec(`(?s)UPDATE otp_verifications.*SET attempts = attempts \+ 1`).WithArgs(newPhone).
			WillReturnResult(sqlmock.NewResult(0, 1))
		env.mock.ExpectExec(`INSERT INTO audit_logs`).WillReturnResult(sqlmock.NewResult(1, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/auth/change-phone/verify", handlers.ChangePhoneVerifyRequest{
			NewPhone: newPhone,
			OTP:      "000000",
		})
		c.Set(middleware.UserContextKey, middleware.UserContext{UserID: userID, Phone: "0771234567"})
		env.handler.VerifyAndChangePhone(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.NoError(t, env.mock.ExpectationsWereMet())
	})
}

// TC-AUTH-017: CompleteBasicProfile validates required names and marks profile_completed = true.
func TestCompleteBasicProfile(t *testing.T) {
	t.Run("Missing required fields returns 400", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()

		c, w := newJSONContext(http.MethodPost, "/api/v1/user/complete-basic-profile", handlers.CompleteBasicProfileRequest{
			FirstName: "Alice",
		})
		c.Set(middleware.UserContextKey, middleware.UserContext{UserID: uuid.New(), Phone: "0771234567"})
		env.handler.CompleteBasicProfile(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("Valid names marks profile_completed = true", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		userID := uuid.New()
		passengerID := uuid.New()
		phone := "0771234567"
		now := time.Now()

		env.mock.ExpectQuery(`SELECT (.+) FROM passengers WHERE user_id`).
			WithArgs(userID).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "profile_completed"}).AddRow(passengerID, userID, false))
		env.mock.ExpectExec(`UPDATE passengers SET first_name`).
			WithArgs("Alice", "Perera", sqlmock.AnyArg(), userID).
			WillReturnResult(sqlmock.NewResult(0, 1))
		env.mock.ExpectExec(`UPDATE users SET first_name`).
			WithArgs("Alice", "Perera", sqlmock.AnyArg(), userID).
			WillReturnResult(sqlmock.NewResult(0, 1))
		env.mock.ExpectExec(`UPDATE passengers SET profile_completed`).
			WithArgs(true, sqlmock.AnyArg(), userID).
			WillReturnResult(sqlmock.NewResult(0, 1))
		env.mock.ExpectQuery(`SELECT (.+) FROM users WHERE id`).
			WithArgs(userID).
			WillReturnRows(userRows(userID, phone, `{"passenger"}`, "active", true))
		env.mock.ExpectQuery(`SELECT (.+) FROM passengers WHERE user_id`).
			WithArgs(userID).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "user_id", "first_name", "last_name", "email", "profile_completed", "created_at", "updated_at",
			}).AddRow(passengerID, userID, "Alice", "Perera", nil, true, now, now))

		c, w := newJSONContext(http.MethodPost, "/api/v1/user/complete-basic-profile", handlers.CompleteBasicProfileRequest{
			FirstName: "Alice",
			LastName:  "Perera",
		})
		c.Set(middleware.UserContextKey, middleware.UserContext{UserID: userID, Phone: phone})
		env.handler.CompleteBasicProfile(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var resp map[string]interface{}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		profile := resp["profile"].(map[string]interface{})
		assert.Equal(t, true, profile["profile_completed"])
		assert.Equal(t, "Alice", profile["first_name"])
		assert.NoError(t, env.mock.ExpectationsWereMet())
	})
}

// TC-AUTH-018: POST & GET /api/v1/admin/otp-master require JWT auth and record/list OTP master entries.
func TestAdminOTPMaster_RoutesAndHandlers(t *testing.T) {
	t.Run("Missing JWT returns 401 on protected router", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()

		gin.SetMode(gin.TestMode)
		router := gin.New()
		otpMaster := router.Group("/api/v1/admin/otp-master")
		otpMaster.Use(middleware.AuthMiddleware(env.jwtService))
		{
			otpMaster.POST("", env.handler.RecordOTPMaster)
			otpMaster.GET("", env.handler.GetOTPMasterRecords)
		}

		req1, _ := http.NewRequest(http.MethodPost, "/api/v1/admin/otp-master", bytes.NewBufferString(`{}`))
		w1 := httptest.NewRecorder()
		router.ServeHTTP(w1, req1)
		assert.Equal(t, http.StatusUnauthorized, w1.Code)

		req2, _ := http.NewRequest(http.MethodGet, "/api/v1/admin/otp-master", nil)
		w2 := httptest.NewRecorder()
		router.ServeHTTP(w2, req2)
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})

	t.Run("RecordOTPMaster stores string OTP and GetOTPMasterRecords lists records", func(t *testing.T) {
		env := setupAuthTestEnv(t, nil)
		defer env.db.Close()
		phone := "0771234567"

		env.mock.ExpectExec(`INSERT INTO otp_master`).
			WithArgs("654321", phone, "lounge_owner").
			WillReturnResult(sqlmock.NewResult(1, 1))

		c, w := newJSONContext(http.MethodPost, "/api/v1/admin/otp-master", handlers.RecordOTPMasterRequest{
			Phone:   phone,
			OTP:     "654321",
			AppName: "lounge_owner",
		})
		env.handler.RecordOTPMaster(c)
		assert.Equal(t, http.StatusOK, w.Code)

		env.mock.ExpectQuery(`SELECT id, otp, phone, app_name FROM otp_master`).
			WithArgs(phone, "lounge_owner", 10).
			WillReturnRows(sqlmock.NewRows([]string{"id", "otp", "phone", "app_name"}).
				AddRow(uuid.New(), "654321", phone, "lounge_owner"))

		c2, w2 := newJSONContext(http.MethodGet, "/api/v1/admin/otp-master?phone_number=0771234567&app_name=lounge_owner&limit=10", nil)
		env.handler.GetOTPMasterRecords(c2)
		assert.Equal(t, http.StatusOK, w2.Code)

		var resp map[string]interface{}
		require.NoError(t, json.Unmarshal(w2.Body.Bytes(), &resp))
		assert.Equal(t, float64(1), resp["total"])
		records := resp["records"].([]interface{})
		first := records[0].(map[string]interface{})
		assert.Equal(t, "654321", first["otp"])
		assert.NoError(t, env.mock.ExpectationsWereMet())
	})
}
