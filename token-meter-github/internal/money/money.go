package money

import (
	"fmt"
	"strconv"
	"strings"
)

// Parse 把「1.5」这种货币金额转成百万分之一。最多保留 6 位小数。
func Parse(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	s = strings.TrimPrefix(s, "¥")
	s = strings.TrimPrefix(s, "$")
	s = strings.ReplaceAll(s, ",", "")
	if strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("金额不能为负")
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 || parts[0] == "" && (len(parts) == 1 || parts[1] == "") {
		return 0, fmt.Errorf("金额格式不正确")
	}
	wholePart := parts[0]
	if wholePart == "" {
		wholePart = "0"
	}
	whole, err := strconv.ParseInt(wholePart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("金额格式不正确")
	}
	frac := "0"
	if len(parts) == 2 {
		frac = parts[1]
		if frac == "" {
			frac = "0"
		}
		for _, r := range frac {
			if r < '0' || r > '9' {
				return 0, fmt.Errorf("金额格式不正确")
			}
		}
		if len(frac) > 6 {
			frac = frac[:6]
		}
	}
	for len(frac) < 6 {
		frac += "0"
	}
	fracN, err := strconv.ParseInt(frac, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("金额格式不正确")
	}
	return whole*1_000_000 + fracN, nil
}

// Format 把百万分之一货币格式化成 4 位小数。
func Format(micro int64) string {
	sign := ""
	if micro < 0 {
		sign = "-"
		micro = -micro
	}
	whole := micro / 1_000_000
	frac := (micro % 1_000_000) / 100
	return fmt.Sprintf("%s%d.%04d", sign, whole, frac)
}
