package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

type object = map[string]any

type stockAPI struct {
	base   string
	client *http.Client
	zte    *zteAPI
}

func (s stockAPI) call(ctx context.Context, method string, password string, fields object) (object, error) {
	if s.zte != nil {
		return s.zte.call(ctx, method, password, fields)
	}
	payload := object{"logon_pwd": password}
	for key, value := range fields {
		if key != "logon_pwd" && key != "password" {
			payload[key] = value
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+"/"+method, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法访问 M3A 原厂管理接口")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("M3A 原厂管理接口返回 HTTP %d", res.StatusCode)
	}
	var result object
	decoder := json.NewDecoder(io.LimitReader(res.Body, 2<<20))
	decoder.UseNumber()
	if decoder.Decode(&result) != nil || result == nil {
		return nil, fmt.Errorf("M3A 原厂管理接口返回无效数据")
	}
	return result, nil
}

func stockOK(result object) bool {
	code := fmt.Sprint(result["code"])
	return code == "200"
}

func stockText(result object, keys ...string) string {
	for _, key := range keys {
		value := result[key]
		if value != nil {
			if text := fmt.Sprint(value); text != "" {
				return text
			}
		}
	}
	return ""
}

func stockInt(result object, keys ...string) int {
	n, _ := strconv.Atoi(stockText(result, keys...))
	return n
}
