package monitor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mib = int64(1024 * 1024)

func TestParseNvidiaSMI_MultiGPU(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   GPUMetrics
	}{
		{
			name: "identical GPUs: mean utilization, summed memory and power, hottest temperature",
			output: "NVIDIA GeForce RTX 4090, 10, 1000, 24564, 34.44, 100.5\n" +
				"NVIDIA GeForce RTX 4090, 30, 3000, 24564, 51, 200.5\n" +
				"NVIDIA GeForce RTX 4090, 20, 2000, 24564, 40, 150\n" +
				"NVIDIA GeForce RTX 4090, 40, 4000, 24564, 45, 120\n",
			want: GPUMetrics{
				Name:        "4x NVIDIA GeForce RTX 4090",
				Percent:     25,
				MemoryUsed:  10000 * mib,
				MemoryTotal: 4 * 24564 * mib,
				Temperature: 51,
				PowerWatts:  571,
			},
		},
		{
			name: "different models are counted, not named",
			output: "NVIDIA GeForce RTX 4090, 10, 1000, 24564, 40, 100\n" +
				"NVIDIA GeForce RTX 3080, 30, 2000, 10240, 50, 200\n",
			want: GPUMetrics{
				Name:        "2 GPUs",
				Percent:     20,
				MemoryUsed:  3000 * mib,
				MemoryTotal: (24564 + 10240) * mib,
				Temperature: 50,
				PowerWatts:  300,
			},
		},
		{
			name:   "a decimal temperature on a single GPU",
			output: "NVIDIA GeForce RTX 4090, 10, 1000, 24564, 34.44, 100.5",
			want: GPUMetrics{
				Name:        "NVIDIA GeForce RTX 4090",
				Percent:     10,
				MemoryUsed:  1000 * mib,
				MemoryTotal: 24564 * mib,
				Temperature: 34,
				PowerWatts:  100,
			},
		},
		{
			name: "a missing utilization is left out of the mean, not counted as zero",
			output: "NVIDIA A100, [N/A], 1000, 40960, 40, 100\n" +
				"NVIDIA A100, 40, 1000, 40960, 40, 100\n",
			want: GPUMetrics{
				Name:        "2x NVIDIA A100",
				Percent:     40,
				MemoryUsed:  2000 * mib,
				MemoryTotal: 2 * 40960 * mib,
				Temperature: 40,
				PowerWatts:  200,
			},
		},
		{
			name:   "[Not Supported] values count as missing",
			output: "NVIDIA A100, 50, 1000, 40960, [Not Supported], [Not Supported]",
			want: GPUMetrics{
				Name:        "NVIDIA A100",
				Percent:     50,
				MemoryUsed:  1000 * mib,
				MemoryTotal: 40960 * mib,
			},
		},
		{
			name:   "a comma inside the GPU name is kept in the name",
			output: "NVIDIA Foo, Rev 2, 10, 1000, 24564, 40, 100",
			want: GPUMetrics{
				Name:        "NVIDIA Foo, Rev 2",
				Percent:     10,
				MemoryUsed:  1000 * mib,
				MemoryTotal: 24564 * mib,
				Temperature: 40,
				PowerWatts:  100,
			},
		},
		{
			name: "one unparseable row does not hide the others",
			output: "NVIDIA GeForce RTX 4090, 10, 1000, 24564, 40, 100\n" +
				"NVIDIA GeForce RTX 4090, oops, 1000, 24564, 40, 100\n" +
				"short row\n",
			want: GPUMetrics{
				Name:        "NVIDIA GeForce RTX 4090",
				Percent:     10,
				MemoryUsed:  1000 * mib,
				MemoryTotal: 24564 * mib,
				Temperature: 40,
				PowerWatts:  100,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseNvidiaSMI(tt.output)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.want, *got)
		})
	}
}

func TestParseNvidiaSMI_NoRowParses(t *testing.T) {
	_, err := parseNvidiaSMI("GPU, oops, 1000, 24564, 40, 100\nshort row")
	require.Error(t, err)
}

func TestParseNvidiaSMI_ErrorTextDoesNotHideHealthyGPUs(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   GPUMetrics
	}{
		{
			name: "[Unknown Error] in one value",
			output: "NVIDIA GeForce RTX 4090, 10, 1000, 24564, 34, 100.50\n" +
				"NVIDIA GeForce RTX 4090, 30, 2000, 24564, 40, [Unknown Error]\n",
			want: GPUMetrics{
				Name:        "2x NVIDIA GeForce RTX 4090",
				Percent:     20,
				MemoryUsed:  3000 * mib,
				MemoryTotal: 2 * 24564 * mib,
				Temperature: 40,
				PowerWatts:  100,
			},
		},
		{
			name: "a GPU nvidia-smi could not query",
			output: "NVIDIA GeForce RTX 4090, 10, 1000, 24564, 34, 100.50\n" +
				"Unable to determine the device handle for GPU0000:02:00.0: Unknown Error\n",
			want: GPUMetrics{
				Name:        "NVIDIA GeForce RTX 4090",
				Percent:     10,
				MemoryUsed:  1000 * mib,
				MemoryTotal: 24564 * mib,
				Temperature: 34,
				PowerWatts:  100,
			},
		},
		{
			name:   "a single GPU with [Unknown Error] power still shows",
			output: "NVIDIA GeForce RTX 4090, 10, 1000, 24564, 34, [Unknown Error]",
			want: GPUMetrics{
				Name:        "NVIDIA GeForce RTX 4090",
				Percent:     10,
				MemoryUsed:  1000 * mib,
				MemoryTotal: 24564 * mib,
				Temperature: 34,
			},
		},
		{
			name:   "a bare N/A in any case is missing",
			output: "NVIDIA A100, n/a, 1000, 40960, N/A, 100",
			want: GPUMetrics{
				Name:        "NVIDIA A100",
				MemoryUsed:  1000 * mib,
				MemoryTotal: 40960 * mib,
				PowerWatts:  100,
			},
		},
		{
			name: "memory is summed only for GPUs that report both used and total",
			output: "NVIDIA A100, 10, 1000, 40960, 40, 100\n" +
				"NVIDIA A100, 10, [N/A], 40960, 40, 100\n",
			want: GPUMetrics{
				Name:        "2x NVIDIA A100",
				Percent:     10,
				MemoryUsed:  1000 * mib,
				MemoryTotal: 40960 * mib,
				Temperature: 40,
				PowerWatts:  200,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseNvidiaSMI(tt.output)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.want, *got)
		})
	}
}
