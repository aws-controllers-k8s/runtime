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
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
)

// The session tags that the IAMRoleSelectorSessionTags feature gate sets on
// the session of a role selected by an IAMRoleSelector. The keys are those
// that the EKS capability for ACK sets, so that an IAM policy can match the
// same aws:PrincipalTag keys with either.
const (
	// sessionTagKeyNamespace is the namespace of the resource.
	sessionTagKeyNamespace = "eks:kubernetes-namespace"
	// sessionTagKeyAPIGroup is the API group of the resource, for example
	// s3.services.k8s.aws.
	sessionTagKeyAPIGroup = "eks:kubernetes-api-group"
)

// sessionTags are the session tags of the AWS requests for one resource. The
// zero value means no session tags, as when no IAMRoleSelector selected the
// role; the API group of an ACK resource is never empty, so a tagged value is
// never the zero value. sessionTags is comparable, and two values are equal
// exactly when they make the same tags, so it keys the sessions of a
// sessionTaggedRoleProvider.
type sessionTags struct {
	namespace string
	apiGroup  string
}

// iamRoleSelectorSessionTags returns the session tags for a resource in the
// given namespace and API group, or none when no IAMRoleSelector selected the
// role.
func iamRoleSelectorSessionTags(selector *ackv1alpha1.IAMRoleSelector, namespace, apiGroup string) sessionTags {
	if selector == nil {
		return sessionTags{}
	}
	return sessionTags{namespace: namespace, apiGroup: apiGroup}
}

// stsTags returns the tags to pass to AssumeRole.
func (t sessionTags) stsTags() []ststypes.Tag {
	if t == (sessionTags{}) {
		return nil
	}
	return []ststypes.Tag{
		{Key: aws.String(sessionTagKeyNamespace), Value: aws.String(t.namespace)},
		{Key: aws.String(sessionTagKeyAPIGroup), Value: aws.String(t.apiGroup)},
	}
}

type sessionTagsContextKey struct{}

// withSessionTags returns a context whose AWS requests assume roles with the
// given session tags.
func withSessionTags(ctx context.Context, tags sessionTags) context.Context {
	return context.WithValue(ctx, sessionTagsContextKey{}, tags)
}

// sessionTagsFromContext returns the session tags set by withSessionTags, and
// whether they were set.
func sessionTagsFromContext(ctx context.Context) (sessionTags, bool) {
	tags, ok := ctx.Value(sessionTagsContextKey{}).(sessionTags)
	return tags, ok
}

// sessionTaggedRoleProvider assumes a role with the session tags of the
// context of each request.
//
// Resource managers are cached per account, region and role, so a single
// aws.Config, and its credentials provider, serves the resources of every
// namespace that uses the role. The provider therefore keeps one session per
// set of tags, rather than one per aws.Config, so that a request never uses
// a session tagged for another resource.
type sessionTaggedRoleProvider struct {
	client  stscreds.AssumeRoleAPIClient
	roleARN string

	mu       sync.Mutex
	sessions map[sessionTags]*aws.CredentialsCache
}

func newSessionTaggedRoleProvider(client stscreds.AssumeRoleAPIClient, roleARN string) *sessionTaggedRoleProvider {
	return &sessionTaggedRoleProvider{
		client:   client,
		roleARN:  roleARN,
		sessions: map[sessionTags]*aws.CredentialsCache{},
	}
}

// Retrieve returns credentials for the session tagged with the tags of ctx.
// It fails when ctx has no tags set, rather than use an untagged session for
// a request that may need a tagged one.
func (p *sessionTaggedRoleProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	tags, ok := sessionTagsFromContext(ctx)
	if !ok {
		return aws.Credentials{}, fmt.Errorf("assuming role %s: no session tags in the request context", p.roleARN)
	}
	return p.session(tags).Retrieve(ctx)
}

func (p *sessionTaggedRoleProvider) session(tags sessionTags) *aws.CredentialsCache {
	p.mu.Lock()
	defer p.mu.Unlock()
	session, ok := p.sessions[tags]
	if !ok {
		session = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(p.client, p.roleARN, func(o *stscreds.AssumeRoleOptions) {
			o.Tags = tags.stsTags()
		}))
		p.sessions[tags] = session
	}
	return session
}
