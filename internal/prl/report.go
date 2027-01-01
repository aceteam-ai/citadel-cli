package prl

// HistogramEdges are the fixed score bucket edges. The last bucket includes 1.
var HistogramEdges = []float64{0.50, 0.60, 0.70, 0.75, 0.80, 0.85, 0.90, 0.95, 1.00}

// MinBucketCount is the smallest count a reported bucket may carry. A bucket
// below it is merged into the next higher one, and a remainder at the top into
// the last reported bucket.
const MinBucketCount = 10

// Bucket is one reported histogram bucket, [Lower, Upper), the last one
// closed at 1.
type Bucket struct {
	Lower float64 `json:"lower"`
	Upper float64 `json:"upper"`
	Count int     `json:"count"`
}

// Histogram buckets scores into HistogramEdges and merges small buckets.
// Scores below the first edge are not counted. When every score together is
// below MinBucketCount the result is one bucket spanning every edge.
func Histogram(scores []float64) []Bucket {
	n := len(HistogramEdges) - 1
	counts := make([]int, n)
	for _, s := range scores {
		for i := n - 1; i >= 0; i-- {
			if s >= HistogramEdges[i] {
				counts[i]++
				break
			}
		}
	}
	var out []Bucket
	cur := Bucket{Lower: HistogramEdges[0]}
	for i := 0; i < n; i++ {
		cur.Count += counts[i]
		cur.Upper = HistogramEdges[i+1]
		if cur.Count >= MinBucketCount {
			out = append(out, cur)
			cur = Bucket{Lower: HistogramEdges[i+1]}
		}
	}
	if len(out) == 0 {
		return []Bucket{{Lower: HistogramEdges[0], Upper: HistogramEdges[n], Count: cur.Count}}
	}
	last := &out[len(out)-1]
	last.Upper = HistogramEdges[n]
	last.Count += cur.Count
	return out
}
