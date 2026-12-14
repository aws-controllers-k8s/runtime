// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package runtime

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
)

// fakeSTS answers AssumeRole with new credentials on every call, recording
// the session tags of each call, and GetCallerIdentity, recording the access
// key that signed it.
type fakeSTS struct {
	mu          sync.Mutex
	assumeRoles []map[string]string
	signedBy    []string
}

func (s *fakeSTS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "text/xml")
	switch r.PostForm.Get("Action") {
	case "AssumeRole":
		tags := map[string]string{}
		for i := 1; r.PostForm.Has(fmt.Sprintf("Tags.member.%d.Key", i)); i++ {
			tags[r.PostForm.Get(fmt.Sprintf("Tags.member.%d.Key", i))] = r.PostForm.Get(fmt.Sprintf("Tags.member.%d.Value", i))
		}
		s.assumeRoles = append(s.assumeRoles, tags)
		fmt.Fprintf(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult>`+
			`<Credentials><AccessKeyId>ASIA%d</AccessKeyId><SecretAccessKey>secret</SecretAccessKey>`+
			`<SessionToken>token</SessionToken><Expiration>%s</Expiration></Credentials>`+
			`<AssumedRoleUser><Arn>%s/session</Arn><AssumedRoleId>AROA:session</AssumedRoleId></AssumedRoleUser>`+
			`</AssumeRoleResult></AssumeRoleResponse>`,
			len(s.assumeRoles), time.Now().Add(time.Hour).UTC().Format(time.RFC3339), irsTeamRoleARN)
	case "GetCallerIdentity":
		// Authorization: AWS4-HMAC-SHA256 Credential=<access key>/<scope>, ...
		credential := strings.SplitN(r.Header.Get("Authorization"), "Credential=", 2)
		if len(credential) != 2 {
			http.Error(w, "unsigned request", http.StatusForbidden)
			return
		}
		s.signedBy = append(s.signedBy, strings.SplitN(credential[1], "/", 2)[0])
		fmt.Fprint(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult>`+
			`<Arn>arn:aws:sts::222222222222:assumed-role/team-a/session</Arn><UserId>AROA:session</UserId>`+
			`<Account>222222222222</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`)
	default:
		http.Error(w, "unexpected action", http.StatusBadRequest)
	}
}

func (s *fakeSTS) calls() ([]map[string]string, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]string{}, s.assumeRoles...), append([]string{}, s.signedBy...)
}

// newSessionTagsTestConfig returns the aws.Config that NewAWSConfig returns
// for the team role, with STS served by a fakeSTS.
func newSessionTagsTestConfig(t *testing.T, gateEnabled bool) (aws.Config, *fakeSTS) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDCONTROLLER")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	fake := &fakeSTS{}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	sc := newTestServiceController(ackcfg.Config{
		FeatureGates: featuregate.FeatureGates{
			featuregate.IAMRoleSelector:            {Enabled: true},
			featuregate.IAMRoleSelectorSessionTags: {Enabled: gateEnabled},
		},
	})
	awsCfg, err := sc.NewAWSConfig(
		context.Background(),
		ackv1alpha1.AWSRegion("us-west-2"),
		&server.URL,
		irsTeamRoleARN,
		schema.GroupVersionKind{Group: "bookstore.services.k8s.aws", Version: "v1alpha1", Kind: "Book"},
		nil,
	)
	require.NoError(t, err)
	return awsCfg, fake
}

// callAs makes an AWS request with the session tags of a resource in the
// given namespace, as the reconciler does, and returns the error.
func callAs(client *sts.Client, namespace string) error {
	ctx := withSessionTags(context.Background(), iamRoleSelectorSessionTags(
		&ackv1alpha1.IAMRoleSelector{}, namespace, "bookstore.services.k8s.aws",
	))
	_, err := client.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	return err
}

func sessionTagsOf(namespace string) map[string]string {
	return map[string]string{
		"eks:kubernetes-namespace": namespace,
		"eks:kubernetes-api-group": "bookstore.services.k8s.aws",
	}
}

// A resource manager, and so its aws.Config, is cached per account, region
// and role, and serves every namespace that uses the role. Each request must
// use a session tagged with the namespace of its own resource.
func TestNewAWSConfig_SessionTags(t *testing.T) {
	awsCfg, fake := newSessionTagsTestConfig(t, true)
	client := sts.NewFromConfig(awsCfg)

	require.NoError(t, callAs(client, "team-a"))
	require.NoError(t, callAs(client, "team-b"))
	require.NoError(t, callAs(client, "team-a"))

	assumeRoles, signedBy := fake.calls()
	assert.Equal(t, []map[string]string{sessionTagsOf("team-a"), sessionTagsOf("team-b")}, assumeRoles,
		"one tagged session per namespace, reused within the namespace")
	assert.Equal(t, []string{"ASIA1", "ASIA2", "ASIA1"}, signedBy,
		"each request is signed with the session of its own namespace")

	// A role that no IAMRoleSelector selected gets an untagged session.
	_, err := client.GetCallerIdentity(withSessionTags(context.Background(), sessionTags{}), &sts.GetCallerIdentityInput{})
	require.NoError(t, err)
	assumeRoles, signedBy = fake.calls()
	require.Len(t, assumeRoles, 3)
	assert.Empty(t, assumeRoles[2])
	assert.Equal(t, "ASIA3", signedBy[3])

	// A request without session tags in its context fails before any
	// AssumeRole, rather than use a session that may be tagged for another
	// resource, or not at all.
	_, err = client.GetCallerIdentity(context.Background(), &sts.GetCallerIdentityInput{})
	require.ErrorContains(t, err, "no session tags in the request context")
	assumeRoles, signedBy = fake.calls()
	assert.Len(t, assumeRoles, 3)
	assert.Len(t, signedBy, 4)
}

// Concurrent requests for resources in different namespaces never share a
// session.
func TestNewAWSConfig_SessionTagsConcurrent(t *testing.T) {
	awsCfg, fake := newSessionTagsTestConfig(t, true)
	client := sts.NewFromConfig(awsCfg)

	namespaces := []string{"team-a", "team-b", "team-c", "team-d"}
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(namespace string) {
			defer wg.Done()
			assert.NoError(t, callAs(client, namespace))
		}(namespaces[i%len(namespaces)])
	}
	wg.Wait()

	assumeRoles, signedBy := fake.calls()
	require.Len(t, assumeRoles, len(namespaces), "one session per namespace")
	sessionOf := map[string]string{} // access key -> namespace
	for i, tags := range assumeRoles {
		sessionOf[fmt.Sprintf("ASIA%d", i+1)] = tags["eks:kubernetes-namespace"]
	}
	perNamespace := map[string]int{}
	for _, key := range signedBy {
		perNamespace[sessionOf[key]]++
	}
	assert.Equal(t, map[string]int{"team-a": 10, "team-b": 10, "team-c": 10, "team-d": 10}, perNamespace)
}

// Without the feature gate, the role is assumed without session tags, and
// one session serves every namespace, as before.
func TestNewAWSConfig_SessionTagsGateDisabled(t *testing.T) {
	awsCfg, fake := newSessionTagsTestConfig(t, false)
	client := sts.NewFromConfig(awsCfg)

	require.NoError(t, callAs(client, "team-a"))
	require.NoError(t, callAs(client, "team-b"))
	_, err := client.GetCallerIdentity(context.Background(), &sts.GetCallerIdentityInput{})
	require.NoError(t, err)

	assumeRoles, signedBy := fake.calls()
	assert.Equal(t, []map[string]string{{}}, assumeRoles)
	assert.Equal(t, []string{"ASIA1", "ASIA1", "ASIA1"}, signedBy)
}

func TestIAMRoleSelectorSessionTags(t *testing.T) {
	assert.Nil(t, iamRoleSelectorSessionTags(nil, "team-a", "s3.services.k8s.aws").stsTags())
	assert.Equal(t, []ststypes.Tag{
		{Key: aws.String("eks:kubernetes-namespace"), Value: aws.String("team-a")},
		{Key: aws.String("eks:kubernetes-api-group"), Value: aws.String("s3.services.k8s.aws")},
	}, iamRoleSelectorSessionTags(&ackv1alpha1.IAMRoleSelector{}, "team-a", "s3.services.k8s.aws").stsTags())

	// A selected cluster-scoped resource has no namespace, and is still tagged.
	assert.Equal(t, []ststypes.Tag{
		{Key: aws.String("eks:kubernetes-namespace"), Value: aws.String("")},
		{Key: aws.String("eks:kubernetes-api-group"), Value: aws.String("s3.services.k8s.aws")},
	}, iamRoleSelectorSessionTags(&ackv1alpha1.IAMRoleSelector{}, "", "s3.services.k8s.aws").stsTags())
}
