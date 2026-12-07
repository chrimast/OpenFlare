// Copyright 2026 Arctel.net
// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"Wavelet/plugins/domain/auth"
	"Wavelet/plugins/infra/database"
	"bufio"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"

	userdomain "Wavelet/plugins/domain/user"

	"github.com/spf13/cobra"
)

const (
	passwdCharset         = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!@#$%^&*"
	defaultPasswordLength = 16
)

func generateRandomPassword(length int) (string, error) {
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	for i, b := range bytes {
		bytes[i] = passwdCharset[int(b)%len(passwdCharset)]
	}
	return string(bytes), nil
}

var resetPasswdCmd = &cobra.Command{
	Use:   "reset-passwd",
	Short: "重置指定账号密码",
	Run: func(_ *cobra.Command, _ []string) {
		ctx := context.Background()

		// Ensure database is initialized
		dbConn := database.DB(ctx)
		if dbConn != nil {
			userdomain.SetDBService(database.NewService(dbConn))
		}

func newResetPasswdCommandWithMigrate(migrateFn func()) *cobra.Command {
	var usernameFlag string
	var passwordFlag string

	cmd := &cobra.Command{
		Use:   "reset-passwd",
		Short: "Reset the password for a specified account",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if migrateFn != nil {
				migrateFn()
			}
			runBootstrap(bootstrap.Options{})

			username, err := resolveUsernameInput(usernameFlag, cmd.InOrStdin(), cmd.OutOrStdout())
			if err != nil {
				log.Fatalf("Failed to read username: %v\n", err)
			}
			username = strings.TrimSpace(input)
			if username == "" {
				log.Fatal("Username must not be empty\n")
			}
		}

		user, err := userdomain.GetUserByUsername(ctx, username)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				log.Fatalf("Error: user '%s' was not found\n", username)
			}
			log.Fatalf("Failed to query user: %v\n", err)
		}

		var password string
		if passwordFlag != "" {
			password = passwordFlag
		} else {
			password, err = generateRandomPassword(defaultPasswordLength)
			if err != nil {
				log.Fatalf("Failed to generate random password: %v\n", err)
			}
		}

		if err := user.SetEncryptedPassword(password); err != nil {
			log.Fatalf("Failed to encrypt password: %v\n", err)
		}

		err = database.DB(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&user).Update("password", user.Password).Error; err != nil {
				return err
			}

			// Invalidate existing tokens
			var tokens []userdomain.AccessToken
			if err := tx.Where("user_id = ?", user.ID).Find(&tokens).Error; err == nil {
				for _, token := range tokens {
					auth.InvalidateCachedToken(ctx, token.TokenHash)
				}
			}

			return tx.Where("user_id = ?", user.ID).Delete(&userdomain.AccessToken{}).Error
		})
		if err != nil {
			log.Fatalf("Failed to reset password: %v\n", err)
		}

		auth.InvalidateCachedUser(ctx, user.ID)

	cmd.Flags().StringVar(&usernameFlag, "user", "", "Username of the account whose password will be reset")
	cmd.Flags().StringVar(&passwordFlag, "password", "", "New password; generated randomly if omitted")
	return cmd
}

func resolveUsernameInput(usernameFlag string, in io.Reader, out io.Writer) (string, error) {
	if username := strings.TrimSpace(usernameFlag); username != "" {
		return username, nil
	}
	if _, err := fmt.Fprint(out, "Enter username: "); err != nil {
		return "", err
	}
	reader := bufio.NewReader(in)
	input, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("failed to read username: %w", err)
	}
	username := strings.TrimSpace(input)
	if username == "" {
		return "", errors.New("username must not be empty")
	}
	return username, nil
}
