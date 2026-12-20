package main

import "testing"

func TestAddressesStayPrivate(t *testing.T) {
	if err := checkAddresses("127.0.0.1:8790", "100.74.1.2:8791"); err != nil {
		t.Error(err)
	}
	for _, c := range [][2]string{
		{"0.0.0.0:8790", "100.74.1.2:8791"}, {"100.74.1.2:8790", "100.74.1.2:8791"}, {":8790", "100.74.1.2:8791"},
		{"127.0.0.1:8790", "0.0.0.0:8791"}, {"127.0.0.1:8790", "192.168.1.2:8791"}, {"127.0.0.1:8790", ""},
	} {
		if checkAddresses(c[0], c[1]) == nil {
			t.Errorf("accepted %v", c)
		}
	}
}
