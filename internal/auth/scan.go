package auth

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Follow the same subscription as the jAccount page. Only the QR image
// leaves the server, never the login UUID, SSO callback or session cookies.
func scan(ctx context.Context, c *http.Client, uuid string, show showQR) error {
	ws, _, err := websocket.Dial(ctx, account+"/jaccount/sub/"+uuid, &websocket.DialOptions{
		HTTPClient: c, HTTPHeader: http.Header{"Origin": {account}},
	})
	if err != nil {
		return errUpstream
	}
	defer ws.CloseNow()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		// jAccount asks the browser to renew the image every minute.
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			if ws.Write(ctx, websocket.MessageText, []byte(`{"type":"UPDATE_QR_CODE"}`)) != nil {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	for {
		var msg struct {
			Type    string
			Payload json.RawMessage
		}
		if wsjson.Read(ctx, ws, &msg) != nil {
			return errUpstream
		}
		switch msg.Type {
		case "LOGIN":
			return nil
		case "ERROR_MESSAGE":
			return errLogin
		case "UPDATE_QR_CODE":
			var update struct {
				TS  json.Number
				Sig string
			}
			if json.Unmarshal(msg.Payload, &update) != nil || update.TS == "" || update.Sig == "" {
				return errUpstream
			}
			q := url.Values{"uuid": {uuid}, "ts": {update.TS.String()}, "sig": {update.Sig}}
			res, err := request(ctx, c, http.MethodGet, account+"/jaccount/qrcode?"+q.Encode())
			if err != nil {
				return err
			}
			img, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
			res.Body.Close()
			if err != nil || res.StatusCode != http.StatusOK || http.DetectContentType(img) != "image/png" {
				return errUpstream
			}
			if err := show(img); err != nil {
				return err
			}
		}
	}
}
