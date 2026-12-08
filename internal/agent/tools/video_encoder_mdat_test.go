package tools

import (
	"os"
	"testing"
)

// TestMdatToAnnexBRealVAAPISamples 用远端真机（UOS + ffmpeg 4.1.9 + hevc_vaapi，
// movflags=frag_every_frame）导出的 mdat 原始字节回归解析路径。
// 该编码器把 mdat 直通写成 Annex-B 起始码而非 AVCC 长度前缀，曾被 avccToAnnexB
// 误拆成单字节 AUD，导致每帧 5 字节、永不关键帧、前端黑屏。
func TestMdatToAnnexBRealVAAPISamples(t *testing.T) {
	cases := []struct {
		file  string
		isKey bool
	}{
		{"testdata/vaapi_hevc_keyframe.bin", true},
		{"testdata/vaapi_hevc_pframe.bin", false},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			mdat, err := os.ReadFile(tc.file)
			if err != nil {
				t.Skip(err)
			}
			out := mdatToAnnexB(mdat)
			if len(out) != len(mdat) {
				t.Fatalf("Annex-B mdat 应原样保留: %d -> %d", len(mdat), len(out))
			}
			if got := hevcHasIDR(out); got != tc.isKey {
				t.Fatalf("关键帧判定不符: 期望 %v 实际 %v", tc.isKey, got)
			}
			if tc.isKey {
				vps, sps, pps := extractHEVCParamSets(out)
				if len(vps) == 0 || len(sps) == 0 || len(pps) == 0 {
					t.Fatalf("关键帧应自带 VPS/SPS/PPS: %d/%d/%d",
						len(vps), len(sps), len(pps))
				}
			}
		})
	}
}
