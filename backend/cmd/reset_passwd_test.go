// Copyright 2026 Arctel.net
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"Wavelet/pkg/testhelper"
	"bytes"
	"strings"
	"testing"
	"time"

	userdomain "Wavelet/plugins/domain/user"
)

func seedTestUser(t *testing.T, id uint64, username string) (*gorm.DB, model.User) {
	t.Helper()
	dbConn, _, cleanup := testhelper.SetupTestEnvironment(t)
	t.Cleanup(cleanup)

	// Seed test user
	user := userdomain.User{
		ID:          1001,
		Username:    "testuser1",
		Nickname:    "Test User 1",
		Email:       "test1@example.com",
		IsActive:    true,
		LastLoginAt: time.Now(),
	}
	require.NoError(t, u.SetEncryptedPassword("oldpassword"))
	require.NoError(t, dbConn.Create(&u).Error)
	return dbConn, u
}

func TestResetPasswdCmd_WithUserAndPassword(t *testing.T) {
	dbConn, u := seedTestUser(t, 1001, "testuser1")

	// Create access token to test invalidation/deletion
	token := userdomain.AccessToken{
		ID:          1,
		UserID:      u.ID,
		Name:        "testtoken",
		TokenHash:   "somehash",
		MaskedToken: "some...",
	}
	require.NoError(t, dbConn.Create(&token).Error)

	cmd := newResetPasswdCommandWithMigrate(nil)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--user", "testuser1", "--password", "newpassword123"})

	require.NoError(t, cmd.ExecuteContext(t.Context()))

	// Capture output
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := rootCmd.Execute()
	w.Close()
	os.Stdout = oldStdout

	if err != nil {
		t.Fatalf("command execute failed: %v", err)
	}

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	output := buf.String()

	if !bytes.Contains([]byte(output), []byte("Password reset successfully")) {
		t.Errorf("expected output to contain success message, got: %s", output)
	}

	// Verify password in DB
	var dbUser userdomain.User
	if err := dbConn.Where("id = ?", user.ID).First(&dbUser).Error; err != nil {
		t.Fatalf("failed to query user from DB: %v", err)
	}
	if !dbUser.CheckPassword("newpassword123") {
		t.Errorf("password was not updated correctly in DB")
	}

	var count int64
	dbConn.Model(&userdomain.AccessToken{}).Where("user_id = ?", user.ID).Count(&count)
	if count != 0 {
		t.Errorf("expected access tokens to be deleted, got %d", count)
	}
}

func TestResetPasswdCmd_WithUserAndRandomPassword(t *testing.T) {
	dbConn, u := seedTestUser(t, 1002, "testuser2")

	// Seed test user
	user := userdomain.User{
		ID:          1002,
		Username:    "testuser2",
		Nickname:    "Test User 2",
		Email:       "test2@example.com",
		IsActive:    true,
		LastLoginAt: time.Now(),
	}
	_ = user.SetEncryptedPassword("oldpassword")
	if err := dbConn.Create(&user).Error; err != nil {
		t.Fatalf("failed to create test user: %v", err)
	}

	require.NoError(t, cmd.ExecuteContext(t.Context()))

	// Reset flags
	usernameFlag = ""
	passwordFlag = ""

	// Execute command with args (no --password)
	rootCmd.SetArgs([]string{"reset-passwd", "--user", "testuser2"})

	// Capture output
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := rootCmd.Execute()
	w.Close()
	os.Stdout = oldStdout

	if err != nil {
		t.Fatalf("command execute failed: %v", err)
	}

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	output := buf.String()

	if !bytes.Contains([]byte(output), []byte("Password reset successfully")) {
		t.Errorf("expected output to contain success message, got: %s", output)
	}

	// Verify password in DB (should be updated and not equal to old one)
	var dbUser userdomain.User
	if err := dbConn.Where("id = ?", user.ID).First(&dbUser).Error; err != nil {
		t.Fatalf("failed to query user from DB: %v", err)
	}
	if dbUser.CheckPassword("oldpassword") {
		t.Errorf("expected password to change, but it matches the old one")
	}
}

func TestResetPasswdCmd_InteractiveMode(t *testing.T) {
	dbConn, u := seedTestUser(t, 1003, "testuser3")

	// Seed test user
	user := userdomain.User{
		ID:          1003,
		Username:    "testuser3",
		Nickname:    "Test User 3",
		Email:       "test3@example.com",
		IsActive:    true,
		LastLoginAt: time.Now(),
	}
	_ = user.SetEncryptedPassword("oldpassword")
	if err := dbConn.Create(&user).Error; err != nil {
		t.Fatalf("failed to create test user: %v", err)
	}

	require.NoError(t, cmd.ExecuteContext(t.Context()))

	// Mock stdin
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer inR.Close()
	defer inW.Close()

	oldStdin := os.Stdin
	os.Stdin = inR
	defer func() { os.Stdin = oldStdin }()

	// Write username to stdin
	_, _ = inW.WriteString("testuser3\n")
	inW.Close()

	// Reset flags
	usernameFlag = ""
	passwordFlag = ""
	rootCmd.SetArgs([]string{"reset-passwd"})

	// Capture output
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err = rootCmd.Execute()
	w.Close()
	os.Stdout = oldStdout

	if err != nil {
		t.Fatalf("command execute failed: %v", err)
	}

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	output := buf.String()

	if !bytes.Contains([]byte(output), []byte("Password reset successfully")) {
		t.Errorf("expected output to contain success message, got: %s", output)
	}

	// Verify user password changed in DB
	var dbUser userdomain.User
	if err := dbConn.Where("id = ?", user.ID).First(&dbUser).Error; err != nil {
		t.Fatalf("failed to query user from DB: %v", err)
	}
	if dbUser.CheckPassword("oldpassword") {
		t.Errorf("expected password to change, but it matches the old one")
	}
}
