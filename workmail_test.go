package main

import (
	"strings"
	"testing"
)

func TestOnlyCompanyAddressesGetAnAccount(t *testing.T) {
	testStore(t)
	for _, m := range []string{"a@gmail.com", " A@GMAIL.COM ", "a+work@googlemail.com", "a@yahoo.co.uk", "a@outlook.co.il", "a@live.nl", "a@icloud.com",
		"a@walla.co.il", "a@netvision.net.il", "a@proton.me", "a@qq.com", "a@mailinator.com", "a@x.mailinator.com", "1+a@users.noreply.github.com", "a@mail.gmail.com"} {
		w := post(registerHandler, "/api/register", `{"email":"`+m+`","password":"long-password","org":"Corp"}`)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "company email") {
			t.Errorf("%s: %d %s", m, w.Code, w.Body)
		}
	}
	for _, m := range []string{"a@corp.example", "a@gmail-tools.com", "a@mygmail.com", "a@live.corp.example", "a@outlook.corp.example", "a@home.name", "a@corp.co.il", "a@hotmail.corporation"} {
		if _, err := createUser(m, "long-password", "Corp"); err != nil {
			t.Errorf("%s was refused: %v", m, err)
		}
	}
	// An account from before the rule still signs in.
	ph, _ := hashPassword("long-password")
	if _, err := pdb.Exec(`INSERT INTO users (email, pass_hash, org_name, license_token, created) VALUES ('old@gmail.com', ?, 'Old', 'k', '2026-09-29T00:00:00Z')`, ph); err != nil {
		t.Fatal(err)
	}
	if w := post(loginHandler, "/api/login", `{"email":"old@gmail.com","password":"long-password"}`); w.Code != 200 {
		t.Errorf("old account: %d %s", w.Code, w.Body)
	}
}
