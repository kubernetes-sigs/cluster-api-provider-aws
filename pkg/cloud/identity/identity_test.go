/*
Copyright 2021 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package identity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/golang/mock/gomock"
	"github.com/google/go-cmp/cmp"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	infrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/services/sts/mock_stsiface"
)

func TestAWSStaticPrincipalTypeProvider(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	secret := &corev1.Secret{
		Data: map[string][]byte{
			"AccessKeyID":     []byte("static-AccessKeyID"),
			"SecretAccessKey": []byte("static-SecretAccessKey"),
		},
	}

	staticProvider := NewAWSStaticPrincipalTypeProvider(&infrav1.AWSClusterStaticIdentity{}, secret)

	stsMock := mock_stsiface.NewMockSTSClient(mockCtrl)
	roleIdentity := &infrav1.AWSClusterRoleIdentity{
		Spec: infrav1.AWSClusterRoleIdentitySpec{
			AWSRoleSpec: infrav1.AWSRoleSpec{
				RoleArn:         "arn:*:iam::*:role/aws-role/firstroleprovider",
				SessionName:     "first-role-provider-session",
				DurationSeconds: 900,
			},
		},
	}

	expiresAt := time.Now()

	roleProvider := &AWSRolePrincipalTypeProvider{
		credentials:    nil,
		Principal:      roleIdentity,
		region:         "us-west-2",
		sourceProvider: staticProvider,
		stsClient:      stsMock,
	}

	roleIdentity2 := &infrav1.AWSClusterRoleIdentity{
		Spec: infrav1.AWSClusterRoleIdentitySpec{
			AWSRoleSpec: infrav1.AWSRoleSpec{
				RoleArn:         "arn:*:iam::*:role/aws-role/secondroleprovider",
				SessionName:     "second-role-provider-session",
				DurationSeconds: 900,
			},
		},
	}

	roleProvider2 := &AWSRolePrincipalTypeProvider{
		credentials:    nil,
		Principal:      roleIdentity2,
		region:         "us-west-2",
		sourceProvider: roleProvider,
		stsClient:      stsMock,
	}

	testCases := []struct {
		name      string
		provider  AWSPrincipalTypeProvider
		expect    func(m *mock_stsiface.MockSTSClientMockRecorder)
		expectErr bool
		value     aws.Credentials
	}{
		{
			name:      "Static provider successfully retrieves",
			provider:  staticProvider,
			expect:    func(m *mock_stsiface.MockSTSClientMockRecorder) {},
			expectErr: false,
			value: aws.Credentials{
				AccessKeyID:     "static-AccessKeyID",
				SecretAccessKey: "static-SecretAccessKey",
				Source:          "StaticCredentials",
				CanExpire:       false,
				Expires:         time.Time{},
			},
		},
		{
			name:     "Role provider with static provider source successfully retrieves",
			provider: roleProvider,
			expect: func(m *mock_stsiface.MockSTSClientMockRecorder) {
				m.AssumeRole(gomock.Any(), &sts.AssumeRoleInput{
					RoleArn:         aws.String(roleIdentity.Spec.RoleArn),
					RoleSessionName: aws.String(roleIdentity.Spec.SessionName),
					DurationSeconds: aws.Int32(roleIdentity.Spec.DurationSeconds),
				}).Return(&sts.AssumeRoleOutput{
					Credentials: &ststypes.Credentials{
						AccessKeyId:     aws.String("assumedAccessKeyId"),
						SecretAccessKey: aws.String("assumedSecretAccessKey"),
						SessionToken:    aws.String("assumedSessionToken"),
						Expiration:      aws.Time(expiresAt),
					},
				}, nil)
			},
			expectErr: false,
			value: aws.Credentials{
				AccessKeyID:     "assumedAccessKeyId",
				SecretAccessKey: "assumedSecretAccessKey",
				SessionToken:    "assumedSessionToken",
				Source:          "AssumeRoleProvider",
				CanExpire:       true,
				Expires:         expiresAt.Add(-assumeRoleExpiryWindow(roleIdentity.Spec.DurationSeconds)),
			},
		},
		{
			name:     "Role provider with role provider source successfully retrieves",
			provider: roleProvider2,
			expect: func(m *mock_stsiface.MockSTSClientMockRecorder) {
				m.AssumeRole(gomock.Any(), &sts.AssumeRoleInput{
					RoleArn:         aws.String(roleIdentity.Spec.RoleArn),
					RoleSessionName: aws.String(roleIdentity.Spec.SessionName),
					DurationSeconds: aws.Int32(roleIdentity.Spec.DurationSeconds),
				}).Return(&sts.AssumeRoleOutput{
					Credentials: &ststypes.Credentials{
						AccessKeyId:     aws.String("assumedAccessKeyId"),
						SecretAccessKey: aws.String("assumedSecretAccessKey"),
						SessionToken:    aws.String("assumedSessionToken"),
						Expiration:      aws.Time(time.Now().AddDate(+1, 0, 0)),
					},
				}, nil)

				m.AssumeRole(gomock.Any(), &sts.AssumeRoleInput{
					RoleArn:         aws.String(roleIdentity2.Spec.RoleArn),
					RoleSessionName: aws.String(roleIdentity2.Spec.SessionName),
					DurationSeconds: aws.Int32(roleIdentity2.Spec.DurationSeconds),
				}).Return(&sts.AssumeRoleOutput{
					Credentials: &ststypes.Credentials{
						AccessKeyId:     aws.String("assumedAccessKeyId2"),
						SecretAccessKey: aws.String("assumedSecretAccessKey2"),
						SessionToken:    aws.String("assumedSessionToken2"),
						Expiration:      aws.Time(expiresAt),
					},
				}, nil)
			},
			expectErr: false,
			value: aws.Credentials{
				AccessKeyID:     "assumedAccessKeyId2",
				SecretAccessKey: "assumedSecretAccessKey2",
				SessionToken:    "assumedSessionToken2",
				Source:          "AssumeRoleProvider",
				CanExpire:       true,
				Expires:         expiresAt.Add(-assumeRoleExpiryWindow(roleIdentity2.Spec.DurationSeconds)),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			tc.expect(stsMock.EXPECT())
			value, err := tc.provider.Retrieve(context.TODO())
			if tc.expectErr {
				g.Expect(err).ToNot(BeNil())
				return
			}

			g.Expect(err).To(BeNil())

			if !cmp.Equal(tc.value, value) {
				t.Fatal("Did not get expected result")
			}
		})
	}
}

func TestAssumeRoleCredentialsCacheExpiryWindow(t *testing.T) {
	newRoleProvider := func(durationSeconds int32, stsClient *mock_stsiface.MockSTSClient) *AWSRolePrincipalTypeProvider {
		staticProvider := NewAWSStaticPrincipalTypeProvider(&infrav1.AWSClusterStaticIdentity{}, &corev1.Secret{
			Data: map[string][]byte{
				"AccessKeyID":     []byte("static-AccessKeyID"),
				"SecretAccessKey": []byte("static-SecretAccessKey"),
			},
		})
		return &AWSRolePrincipalTypeProvider{
			Principal: &infrav1.AWSClusterRoleIdentity{
				Spec: infrav1.AWSClusterRoleIdentitySpec{
					AWSRoleSpec: infrav1.AWSRoleSpec{
						RoleArn:         "arn:aws:iam::123456789012:role/test",
						SessionName:     "test-session",
						DurationSeconds: durationSeconds,
					},
				},
			},
			region:         "us-west-2",
			sourceProvider: staticProvider,
			stsClient:      stsClient,
		}
	}

	assumeRoleOutput := func(accessKey string, expiration time.Time) *sts.AssumeRoleOutput {
		return &sts.AssumeRoleOutput{
			Credentials: &ststypes.Credentials{
				AccessKeyId:     aws.String(accessKey),
				SecretAccessKey: aws.String("secret"),
				SessionToken:    aws.String("token"),
				Expiration:      aws.Time(expiration),
			},
		}
	}

	t.Run("renews credentials within 20-minute expiry window for 1-hour session", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		stsMock := mock_stsiface.NewMockSTSClient(mockCtrl)
		now := time.Now()
		gomock.InOrder(
			stsMock.EXPECT().AssumeRole(gomock.Any(), gomock.Any()).Return(
				assumeRoleOutput("expiring-soon", now.Add(14*time.Minute)), nil,
			).Times(1),
			stsMock.EXPECT().AssumeRole(gomock.Any(), gomock.Any()).Return(
				assumeRoleOutput("refreshed", now.Add(60*time.Minute)), nil,
			).Times(1),
		)

		roleProvider := newRoleProvider(3600, stsMock)

		creds, err := roleProvider.Retrieve(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(creds.AccessKeyID).To(Equal("expiring-soon"))

		creds, err = roleProvider.Retrieve(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(creds.AccessKeyID).To(Equal("refreshed"))

		creds, err = roleProvider.Retrieve(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(creds.AccessKeyID).To(Equal("refreshed"))
	})

	t.Run("caps expiry window to half of short 900s session", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		now := time.Now()

		stsFreshMock := mock_stsiface.NewMockSTSClient(mockCtrl)
		stsFreshMock.EXPECT().AssumeRole(gomock.Any(), gomock.Any()).Return(
			assumeRoleOutput("short-fresh", now.Add(14*time.Minute)), nil,
		).Times(1)

		freshProvider := newRoleProvider(900, stsFreshMock)
		creds, err := freshProvider.Retrieve(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(creds.AccessKeyID).To(Equal("short-fresh"))

		creds, err = freshProvider.Retrieve(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(creds.AccessKeyID).To(Equal("short-fresh"))

		stsExpiringMock := mock_stsiface.NewMockSTSClient(mockCtrl)
		gomock.InOrder(
			stsExpiringMock.EXPECT().AssumeRole(gomock.Any(), gomock.Any()).Return(
				assumeRoleOutput("short-expiring", now.Add(5*time.Minute)), nil,
			).Times(1),
			stsExpiringMock.EXPECT().AssumeRole(gomock.Any(), gomock.Any()).Return(
				assumeRoleOutput("short-refreshed", now.Add(15*time.Minute)), nil,
			).Times(1),
		)

		expiringProvider := newRoleProvider(900, stsExpiringMock)
		creds, err = expiringProvider.Retrieve(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(creds.AccessKeyID).To(Equal("short-expiring"))

		creds, err = expiringProvider.Retrieve(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(creds.AccessKeyID).To(Equal("short-refreshed"))

		creds, err = expiringProvider.Retrieve(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(creds.AccessKeyID).To(Equal("short-refreshed"))
	})

	t.Run("caps expiry window against default SDK session duration when omitted", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		g.Expect(assumeRoleExpiryWindow(0)).To(Equal(stscreds.DefaultDuration / 2))

		now := time.Now()
		stsMock := mock_stsiface.NewMockSTSClient(mockCtrl)
		stsMock.EXPECT().AssumeRole(gomock.Any(), gomock.Any()).Return(
			assumeRoleOutput("default-duration-creds", now.Add(stscreds.DefaultDuration)), nil,
		).Times(1)

		roleProvider := newRoleProvider(0, stsMock)
		creds, err := roleProvider.Retrieve(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(creds.AccessKeyID).To(Equal("default-duration-creds"))
		g.Expect(creds.Expires.After(now)).To(BeTrue(), "expected cached credentials to remain valid when DurationSeconds is omitted")

		// A second retrieval must hit the cache instead of re-calling STS.
		creds, err = roleProvider.Retrieve(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(creds.AccessKeyID).To(Equal("default-duration-creds"))
	})
}

type rotatingSourceProvider struct {
	calls atomic.Int32
}

func (r *rotatingSourceProvider) Retrieve(_ context.Context) (aws.Credentials, error) {
	switch r.calls.Add(1) {
	case 1:
		return aws.Credentials{
			AccessKeyID:     "source-key-1",
			SecretAccessKey: "source-secret-1",
			CanExpire:       true,
			Expires:         time.Now().Add(-time.Second),
		}, nil
	case 2:
		return aws.Credentials{
			AccessKeyID:     "source-key-2",
			SecretAccessKey: "source-secret-2",
			CanExpire:       true,
			Expires:         time.Now().Add(-time.Second),
		}, nil
	default:
		return aws.Credentials{
			AccessKeyID:     "source-key-3",
			SecretAccessKey: "source-secret-3",
			CanExpire:       true,
			Expires:         time.Now().Add(-time.Second),
		}, nil
	}
}

func (r *rotatingSourceProvider) Hash() (string, error) {
	return "rotating-source", nil
}

func (r *rotatingSourceProvider) Name() string {
	return "rotating-source"
}

func TestAWSRolePrincipalTypeProviderUsesLiveSourceProvider(t *testing.T) {
	g := NewWithT(t)

	var call atomic.Int32
	var authHeaders []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		n := call.Add(1)
		exp := time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339)
		ak := "target-key-1"
		if n > 1 {
			exp = time.Now().UTC().Add(60 * time.Minute).Format(time.RFC3339)
			ak = "target-key-2"
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">` +
			`<AssumeRoleResult><Credentials>` +
			`<AccessKeyId>` + ak + `</AccessKeyId>` +
			`<SecretAccessKey>secret</SecretAccessKey>` +
			`<SessionToken>token</SessionToken>` +
			`<Expiration>` + exp + `</Expiration>` +
			`</Credentials></AssumeRoleResult></AssumeRoleResponse>`))
	}))
	defer srv.Close()
	t.Setenv("AWS_ENDPOINT_URL_STS", srv.URL)

	source := &rotatingSourceProvider{}
	roleProvider := &AWSRolePrincipalTypeProvider{
		Principal: &infrav1.AWSClusterRoleIdentity{
			Spec: infrav1.AWSClusterRoleIdentitySpec{
				AWSRoleSpec: infrav1.AWSRoleSpec{
					RoleArn:         "arn:aws:iam::123456789012:role/test",
					SessionName:     "test-session",
					DurationSeconds: 900,
				},
			},
		},
		region:         "us-west-2",
		sourceProvider: source,
	}

	creds, err := roleProvider.Retrieve(context.Background())
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(creds.AccessKeyID).To(Equal("target-key-1"))

	// First credentials expire in 5m (< 7m30s window), so Retrieve refreshes via STS
	// and must pull fresh credentials from sourceProvider instead of a static snapshot.
	creds, err = roleProvider.Retrieve(context.Background())
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(creds.AccessKeyID).To(Equal("target-key-2"))
	g.Expect(authHeaders).To(HaveLen(2))
	g.Expect(strings.Contains(authHeaders[0], "Credential=source-key-2/")).To(BeTrue(), "first call header: %s", authHeaders[0])
	g.Expect(strings.Contains(authHeaders[1], "Credential=source-key-3/")).To(BeTrue(), "second call header: %s", authHeaders[1])
}
