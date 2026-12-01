package main

import "testing"

func TestClassify(t *testing.T) {
	cases := map[string]outcome{
		`Error: 500-InternalError, Out of host capacity.`:                           noCapacity,
		`Out of capacity for shape VM.Standard.A1.Flex in availability domain AD-1`: noCapacity,
		`Error: 429-TooManyRequests, Too many requests for the user`:                throttled,
		`Error: 401-NotAuthenticated, The required information to complete`:         failed,
		`Error: 404-NotAuthorizedOrNotFound`:                                        failed,
	}
	for in, want := range cases {
		if got := classify(in); got != want {
			t.Errorf("classify(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestDestructive(t *testing.T) {
	plan := []byte(`{"resource_changes":[
		{"address":"oci_core_vcn.main","change":{"actions":["no-op"]}},
		{"address":"oci_core_instance.node","change":{"actions":["create"]}},
		{"address":"oci_core_subnet.public","change":{"actions":["delete","create"]}},
		{"address":"oci_core_security_list.node","change":{"actions":["update"]}}
	]}`)
	del, err := destructive(plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(del) != 1 || del[0] != "oci_core_subnet.public" {
		t.Fatalf("destructive = %v, want only the replaced subnet", del)
	}

	safe, err := destructive([]byte(`{"resource_changes":[{"address":"a","change":{"actions":["create"]}}]}`))
	if err != nil || len(safe) != 0 {
		t.Fatalf("create-only plan flagged: %v %v", safe, err)
	}
	if _, err := destructive([]byte(`not json`)); err == nil {
		t.Fatal("bad JSON accepted")
	}
}
