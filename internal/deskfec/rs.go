package deskfec

// GF(256) 上的系统码 Reed-Solomon（Cauchy 矩阵），零依赖、无汇编，只给桌面流数据报用：
// 每块 k 个数据片 + m 个校验片，任意收到 k 片即可恢复整块。选 Cauchy 矩阵是因为它的任意
// 方子阵都可逆（编码矩阵 = [I; C]），解码时按「收到的 k 个位置」拼出 k×k 矩阵求逆即可，
// 不需要 Vandermonde 那套对角缩放。
//
// 约束：k + m <= 255（GF(256) 的乘法群阶），k >= 1，m >= 0。
// 性能：k=32 时每块约 1M 次字节乘加（~1ms 量级），4K 关键帧通常 1~4 块。

const (
	gfPoly = 0x11d // x^8 + x^4 + x^3 + x^2 + 1
)

var (
	gfExp      [512]byte
	gfLog      [256]byte
	gfMulTable [256][256]byte
)

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = byte(x)
		gfLog[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= gfPoly
		}
	}
	for i := 255; i < len(gfExp); i++ {
		gfExp[i] = gfExp[i-255]
	}
	for a := 1; a < 256; a++ {
		la := int(gfLog[a])
		for b := 1; b < 256; b++ {
			gfMulTable[a][b] = gfExp[la+int(gfLog[b])]
		}
	}
}

func gfMul(a, b byte) byte {
	return gfMulTable[a][b]
}

func gfInv(a byte) byte {
	if a == 0 {
		panic("deskfec: inverse of zero")
	}
	return gfExp[255-int(gfLog[a])]
}

// generatorRow 返回编码矩阵第 pos 行的系数（长度 k，作用于 k 个数据片）。
//   - pos < k：单位向量（数据片本身）
//   - pos >= k：Cauchy 行 row r = pos-k：coeff[j] = 1 / (x_r xor y_j)，x_r = r，
//     y_j = m + j
func generatorRow(pos, k, m int) []byte {
	row := make([]byte, k)
	if pos < k {
		row[pos] = 1
		return row
	}
	r := pos - k
	xr := byte(r)
	for j := 0; j < k; j++ {
		yj := byte(m + j)
		row[j] = gfInv(xr ^ yj)
	}
	return row
}

// rsEncodeInto 由 k 个数据片（shards[0..k-1]）计算 m 个校验片并写入 shards[k..k+m-1]
// （目标片由调用方分配且会被覆盖）。用于编码热路径：数据片/校验片直接落在最终数据报
// 缓冲里，省掉中间切片与一次整块拷贝。
func rsEncodeInto(shards [][]byte, k, m int) {
	shardLen := len(shards[0])
	for i := 0; i < m; i++ {
		row := generatorRow(k+i, k, m)
		p := shards[k+i]
		for t := range p {
			p[t] = 0
		}
		for j := 0; j < k; j++ {
			c := row[j]
			if c == 0 {
				continue
			}
			mulRow := &gfMulTable[c]
			d := shards[j]
			for t := 0; t < shardLen; t++ {
				p[t] ^= mulRow[d[t]]
			}
		}
	}
}

// rsEncode 由 k 个数据片（等长）生成 m 个校验片（返回新分配的切片，供测试/一般用途）。
func rsEncode(data [][]byte, m int) [][]byte {
	k := len(data)
	shardLen := len(data[0])
	shards := make([][]byte, k+m)
	copy(shards, data)
	for i := 0; i < m; i++ {
		shards[k+i] = make([]byte, shardLen)
	}
	rsEncodeInto(shards, k, m)
	return shards[k:]
}

// rsReconstruct 用任意 k 个可用片恢复全部 k 个数据片。
// shards 长度 k+m，缺失位置为 nil；成功时原地补齐 shards[0..k-1] 并返回 true。
// 可用片不足 k 或矩阵奇异（理论上 Cauchy 不会）返回 false。
func rsReconstruct(shards [][]byte, k, m int) bool {
	var have []int
	for i := 0; i < k+m && len(have) < k; i++ {
		if shards[i] != nil {
			have = append(have, i)
		}
	}
	if len(have) < k {
		return false
	}
	// 只取前 k 个可用片（多余的不用）。
	have = have[:k]
	// 数据片全齐：不需要算。
	allData := true
	for i := 0; i < k; i++ {
		if shards[i] == nil {
			allData = false
			break
		}
	}
	if allData {
		return true
	}
	// 解线性方程组：M * data = rhs，其中 M 的第 r 行是 generatorRow(have[r])。
	inv, ok := gfInvertMatrix(have, k, m)
	if !ok {
		return false
	}
	shardLen := len(shards[have[0]])
	// 仅对缺失的数据片（shards[j] == nil）做矩阵恢复，避免缺 1 片时重算并新分配全部 k 个数据片。
	recovered := make([][]byte, k)
	for j := 0; j < k; j++ {
		if shards[j] != nil {
			continue
		}
		out := make([]byte, shardLen)
		for r := 0; r < k; r++ {
			c := inv[j][r]
			if c == 0 {
				continue
			}
			mulRow := &gfMulTable[c]
			src := shards[have[r]]
			for t := 0; t < shardLen; t++ {
				out[t] ^= mulRow[src[t]]
			}
		}
		recovered[j] = out
	}
	for j := 0; j < k; j++ {
		if shards[j] == nil {
			shards[j] = recovered[j]
		}
	}
	return true
}

// gfInvertMatrix 构造 M（k×k，行为 generatorRow(have[r])）并求逆。返回 false 表示奇异。
func gfInvertMatrix(have []int, k, m int) ([][]byte, bool) {
	aug := make([][]byte, k)
	for r := 0; r < k; r++ {
		row := generatorRow(have[r], k, m)
		full := make([]byte, k*2)
		copy(full, row)
		full[k+r] = 1 // 右半单位阵
		aug[r] = full
	}
	for col := 0; col < k; col++ {
		pivot := -1
		for r := col; r < k; r++ {
			if aug[r][col] != 0 {
				pivot = r
				break
			}
		}
		if pivot < 0 {
			return nil, false
		}
		if pivot != col {
			aug[col], aug[pivot] = aug[pivot], aug[col]
		}
		invP := gfInv(aug[col][col])
		if invP != 1 {
			for c := 0; c < k*2; c++ {
				aug[col][c] = gfMul(aug[col][c], invP)
			}
		}
		for r := 0; r < k; r++ {
			if r == col || aug[r][col] == 0 {
				continue
			}
			f := aug[r][col]
			for c := 0; c < k*2; c++ {
				aug[r][c] ^= gfMul(f, aug[col][c])
			}
		}
	}
	out := make([][]byte, k)
	for r := 0; r < k; r++ {
		out[r] = append([]byte(nil), aug[r][k:]...)
	}
	return out, true
}
