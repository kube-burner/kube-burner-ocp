// Copyright 2026 The Kube-burner Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package workloads

import (
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestGenerateKrknPasswordHash(t *testing.T) {
	first, err := generateKrknPasswordHash()
	if err != nil {
		t.Fatalf("generateKrknPasswordHash() failed: %v", err)
	}
	second, err := generateKrknPasswordHash()
	if err != nil {
		t.Fatalf("generateKrknPasswordHash() failed: %v", err)
	}
	if first == second {
		t.Fatal("generateKrknPasswordHash() returned the same hash twice")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(first), []byte("not-the-generated-password")); err == nil {
		t.Fatal("generated hash unexpectedly accepted an unrelated password")
	}
	if cost, err := bcrypt.Cost([]byte(first)); err != nil || cost != bcrypt.DefaultCost {
		t.Fatalf("generated hash cost = %d, err = %v; want bcrypt cost %d", cost, err, bcrypt.DefaultCost)
	}
}
