package meter

// Price 是某个模型每百万 token 的单价，单位是货币的百万分之一。
type Price struct {
	Input int64
	Output int64
	Cache int64
}

// CostMicro 计算一次调用的费用。
// 缓存单价为 0 时，缓存 token 按输入单价计。
// 推理 token 已包含在输出 token 里，这里不再加一次。
func CostMicro(p Price, prompt, cached, completion int) int64 {
	if prompt < 0 {
		prompt = 0
	}
	if cached < 0 {
		cached = 0
	}
	if completion < 0 {
		completion = 0
	}
	if cached > prompt {
		cached = prompt
	}
	cachePrice := p.Cache
	if cachePrice == 0 {
		cachePrice = p.Input
	}
	fresh := prompt - cached
	return mulDiv(int64(fresh), p.Input) + mulDiv(int64(cached), cachePrice) + mulDiv(int64(completion), p.Output)
}

func mulDiv(tokens, pricePerMillion int64) int64 {
	if tokens <= 0 || pricePerMillion <= 0 {
		return 0
	}
	return (tokens*pricePerMillion + 500_000) / 1_000_000
}
