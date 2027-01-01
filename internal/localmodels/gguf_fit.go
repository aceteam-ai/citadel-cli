package localmodels

import (
	"fmt"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"
)

type GGUFHardware struct {
	GPUFreeBytes  uint64
	RAMFreeBytes  uint64
	DiskFreeBytes uint64
	Driver        string
}

type GGUFFit struct {
	Tier              string
	ContextTokens     uint64
	DownloadBytes     uint64
	GPUWeightBytes    uint64
	RAMWeightBytes    uint64
	LazyDiskBytes     uint64
	ExpertLayersOnCPU []int
}

const (
	ggufComputeOverhead = uint64(1_500_000_000)
	ggufFitMargin       = uint64(1_070_000_000)
	ggufHostBuffers     = uint64(1_350_000_000)
	ggufRAMReserve      = uint64(4_300_000_000)
)

func ggufExpertLayer(name string) (int, bool) {
	if !strings.HasPrefix(name, "blk.") || !strings.Contains(name, "_exps.") {
		return 0, false
	}
	rest := strings.TrimPrefix(name, "blk.")
	index, _, ok := strings.Cut(rest, ".")
	if !ok {
		return 0, false
	}
	layer, err := strconv.Atoi(index)
	return layer, err == nil && layer >= 0 && layer < 10000
}

func addGGUFBytes(total *uint64, value uint64) error {
	if value > math.MaxUint64-*total {
		return fmt.Errorf("GGUF size overflow")
	}
	*total += value
	return nil
}

// inheritSplitArchitectures binds each numbered shard to its first shard.
// GGUF split writers keep model metadata on shard zero, so later shards may
// carry only split keys and tensors. Work on a copy of the caller's headers.
func inheritSplitArchitectures(headers []GGUFHeader) ([]GGUFHeader, error) {
	result := append([]GGUFHeader(nil), headers...)
	type shardSet struct {
		count uint16
		index map[uint16]int
	}
	sets := map[string]*shardSet{}
	for i, header := range result {
		match := hfShardName.FindStringSubmatch(path.Base(header.Path))
		if header.SplitCount == 0 {
			if match != nil {
				return nil, fmt.Errorf("GGUF shard is missing split metadata")
			}
			continue
		}
		if match == nil {
			return nil, fmt.Errorf("GGUF split metadata requires a numbered shard")
		}
		fileNo, _ := strconv.Atoi(match[2])
		fileCount, _ := strconv.Atoi(match[3])
		if fileNo != int(header.SplitNo)+1 || fileCount != int(header.SplitCount) ||
			header.SplitCount < 2 || header.SplitNo >= header.SplitCount {
			return nil, fmt.Errorf("GGUF split metadata differs from shard name")
		}
		key := path.Join(path.Dir(header.Path), strings.ToLower(match[1]))
		set := sets[key]
		if set == nil {
			set = &shardSet{count: header.SplitCount, index: map[uint16]int{}}
			sets[key] = set
		}
		if set.count != header.SplitCount {
			return nil, fmt.Errorf("inconsistent GGUF split count")
		}
		if _, duplicate := set.index[header.SplitNo]; duplicate {
			return nil, fmt.Errorf("duplicate GGUF split shard")
		}
		set.index[header.SplitNo] = i
	}
	for _, set := range sets {
		first, present := set.index[0]
		if !present || len(set.index) != int(set.count) || result[first].Architecture == "" {
			return nil, fmt.Errorf("incomplete GGUF split architecture")
		}
		architecture := result[first].Architecture
		for _, i := range set.index {
			if result[i].Architecture != "" && result[i].Architecture != architecture {
				return nil, fmt.Errorf("mixed GGUF split architectures")
			}
			result[i].Architecture = architecture
		}
	}
	return result, nil
}

// PlanGGUFFit uses measured free capacity and tensor extents. The Qwen4Exp
// n-gram table remains disk backed; routed experts may move to system RAM.
// Other architectures must fit their complete weights on the GPU.
func PlanGGUFFit(headers []GGUFHeader, hardware GGUFHardware, contextTokens uint64, images bool) (GGUFFit, error) {
	if len(headers) == 0 || len(headers) > 256 || hardware.Driver == "" ||
		hardware.GPUFreeBytes == 0 || hardware.RAMFreeBytes == 0 || hardware.DiskFreeBytes == 0 ||
		contextTokens == 0 || contextTokens > 1<<20 {
		return GGUFFit{}, fmt.Errorf("incomplete GGUF planning inputs")
	}
	var err error
	headers, err = inheritSplitArchitectures(headers)
	if err != nil {
		return GGUFFit{}, err
	}
	result := GGUFFit{ContextTokens: contextTokens}
	var always, vision uint64
	experts := map[int]uint64{}
	architecture := ""
	for _, header := range headers {
		if header.FileSize == 0 || len(header.Tensors) == 0 || header.Architecture == "" {
			return GGUFFit{}, fmt.Errorf("incomplete GGUF header")
		}
		if err := addGGUFBytes(&result.DownloadBytes, header.FileSize); err != nil {
			return GGUFFit{}, err
		}
		projector := strings.HasPrefix(strings.ToLower(path.Base(header.Path)), "mmproj-") || strings.HasPrefix(strings.ToLower(header.Architecture), "clip")
		if !projector {
			if header.ContextLength > 0 && contextTokens > header.ContextLength {
				return GGUFFit{}, fmt.Errorf("requested context exceeds GGUF limit")
			}
			if architecture != "" && architecture != header.Architecture {
				return GGUFFit{}, fmt.Errorf("mixed GGUF architectures")
			}
			architecture = header.Architecture
		}
		for _, tensor := range header.Tensors {
			if tensor.Bytes == 0 {
				return GGUFFit{}, fmt.Errorf("unsized GGUF tensor")
			}
			switch {
			case projector:
				if err := addGGUFBytes(&vision, tensor.Bytes); err != nil {
					return GGUFFit{}, err
				}
			case header.Architecture == "qwen4exp" && tensor.Name == "per_layer_token_embd.weight":
				if err := addGGUFBytes(&result.LazyDiskBytes, tensor.Bytes); err != nil {
					return GGUFFit{}, err
				}
			case header.Architecture == "qwen4exp":
				if layer, ok := ggufExpertLayer(tensor.Name); ok {
					bytes := experts[layer]
					if err := addGGUFBytes(&bytes, tensor.Bytes); err != nil {
						return GGUFFit{}, err
					}
					experts[layer] = bytes
				} else if err := addGGUFBytes(&always, tensor.Bytes); err != nil {
					return GGUFFit{}, err
				}
			default:
				if err := addGGUFBytes(&always, tensor.Bytes); err != nil {
					return GGUFFit{}, err
				}
			}
		}
	}
	if architecture == "" {
		return GGUFFit{}, fmt.Errorf("GGUF model weights are missing")
	}
	if architecture != "qwen4exp" {
		return GGUFFit{}, fmt.Errorf("fit estimate for GGUF architecture %q is not verified", architecture)
	}
	if result.DownloadBytes > hardware.DiskFreeBytes || hardware.DiskFreeBytes-result.DownloadBytes < hfDiskReserve {
		return GGUFFit{}, fmt.Errorf("insufficient disk space for GGUF model")
	}
	// The Qwen4Exp estimate includes full-attention KV cache, linear state,
	// native engine buffers and a margin. All are conservative estimates.
	kvBytes := contextTokens*23*1024 + 70_000_000
	reserve := ggufComputeOverhead + ggufFitMargin + kvBytes
	if images {
		reserve += vision
	}
	if reserve >= hardware.GPUFreeBytes || always > hardware.GPUFreeBytes-reserve {
		return GGUFFit{}, fmt.Errorf("model backbone exceeds available VRAM")
	}
	capacity := hardware.GPUFreeBytes - reserve - always
	var expertTotal uint64
	type layerSize struct {
		index int
		bytes uint64
	}
	ordered := make([]layerSize, 0, len(experts))
	for index, bytes := range experts {
		if err := addGGUFBytes(&expertTotal, bytes); err != nil {
			return GGUFFit{}, err
		}
		ordered = append(ordered, layerSize{index, bytes})
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].bytes != ordered[j].bytes {
			return ordered[i].bytes > ordered[j].bytes
		}
		return ordered[i].index < ordered[j].index
	})
	for _, layer := range ordered {
		if expertTotal <= capacity {
			break
		}
		expertTotal -= layer.bytes
		result.RAMWeightBytes += layer.bytes
		result.ExpertLayersOnCPU = append(result.ExpertLayersOnCPU, layer.index)
	}
	if expertTotal > capacity || result.RAMWeightBytes > math.MaxUint64-ggufHostBuffers ||
		result.RAMWeightBytes+ggufHostBuffers > hardware.RAMFreeBytes ||
		hardware.RAMFreeBytes-result.RAMWeightBytes-ggufHostBuffers < ggufRAMReserve {
		return GGUFFit{}, fmt.Errorf("model requires more free system RAM")
	}
	result.GPUWeightBytes = always + expertTotal
	sort.Ints(result.ExpertLayersOnCPU)
	switch {
	case len(result.ExpertLayersOnCPU) <= 8:
		result.Tier = "Fast"
	case len(result.ExpertLayersOnCPU) <= 24:
		result.Tier = "Good"
	default:
		result.Tier = "Slow"
	}
	return result, nil
}
