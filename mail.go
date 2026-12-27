package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

/*
   ======================================================================
   EMAIL (RESEND)
   ----------------------------------------------------------------------
   Active as soon as these are set in the environment:
     RESEND_API_KEY   re_…
     MAIL_FROM        Lumina NetOS <no-reply@your-domain>   (a domain verified at Resend)
   Over HTTPS, because free services on Render cannot reach mail servers (SMTP).
   ======================================================================
*/

var resendAPI = "https://api.resend.com/emails"

func mailOn() bool { return os.Getenv("RESEND_API_KEY") != "" && os.Getenv("MAIL_FROM") != "" }

func sendMail(to, subject, text string) error {
	body, _ := json.Marshal(map[string]any{"from": os.Getenv("MAIL_FROM"), "to": []string{to}, "subject": subject, "text": text})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resendAPI, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv("RESEND_API_KEY"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "lumina-portal/1.0") // requests without a name of their own are refused
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("the mail service answered %d: %s", resp.StatusCode, b)
	}
	return nil
}
