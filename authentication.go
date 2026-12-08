package main

import (
	"context"
	"errors"
	"net/http"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

var (
	errInvalidLogin   = errors.New("wrong Matrix username or password")
	errLoginLimited   = errors.New("the Matrix homeserver is rate limiting sign-ins")
	errSessionRevoked = errors.New("Matrix session revoked")
)

type matrixIdentity struct {
	User   id.UserID
	Device id.DeviceID
}

type matrixSession struct {
	matrixIdentity
	AccessToken string
	RecoveryKey string
}

func matrixClient(cfg Config, session matrixSession) (*mautrix.Client, error) {
	client, err := mautrix.NewClient(cfg.Homeserver, session.User, session.AccessToken)
	if err != nil {
		return nil, err
	}
	client.DeviceID = session.Device
	client.Client.CheckRedirect = matrixRedirect
	client.ExternalClient = publicFileClient
	client.DefaultHTTPRetries = 0
	return client, nil
}

func isMatrixRevocation(err error) bool {
	return errors.Is(err, mautrix.MUnknownToken) || errors.Is(err, mautrix.MMissingToken) || errors.Is(err, mautrix.MUserDeactivated)
}

func verifyMatrixSession(ctx context.Context, cfg Config, session matrixSession) (*mautrix.Client, error) {
	if session.AccessToken == "" || session.User == "" || session.Device == "" {
		return nil, errSessionRevoked
	}
	client, err := matrixClient(cfg, session)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var actual *struct {
		mautrix.RespWhoami
		IsGuest bool `json:"is_guest"`
	}
	_, err = client.MakeRequest(ctx, http.MethodGet, client.BuildClientURL("v3", "account", "whoami"), nil, &actual)
	if isMatrixRevocation(err) {
		return nil, errSessionRevoked
	}
	if err != nil {
		return nil, err
	}
	if actual == nil || actual.UserID != session.User || actual.DeviceID != session.Device ||
		actual.IsGuest || actual.UserID.Homeserver() != cfg.ServerName {
		return nil, errSessionRevoked
	}
	return client, nil
}

func loginMatrix(ctx context.Context, cfg Config, user, password string) (matrixSession, error) {
	if user == "" || password == "" {
		return matrixSession{}, errInvalidLogin
	}
	client, err := matrixClient(cfg, matrixSession{})
	if err != nil {
		return matrixSession{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	response, err := client.Login(ctx, &mautrix.ReqLogin{
		Type:                     mautrix.AuthTypePassword,
		Identifier:               mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: user},
		Password:                 password,
		InitialDeviceDisplayName: cfg.DeviceName,
	})
	switch {
	case errors.Is(err, mautrix.MForbidden), errors.Is(err, mautrix.MUserDeactivated):
		return matrixSession{}, errInvalidLogin
	case errors.Is(err, mautrix.MLimitExceeded):
		return matrixSession{}, errLoginLimited
	case err != nil:
		return matrixSession{}, err
	case response == nil:
		return matrixSession{}, errors.New("empty Matrix login response")
	}
	session := matrixSession{matrixIdentity: matrixIdentity{response.UserID, response.DeviceID}, AccessToken: response.AccessToken}
	return session, nil
}
