package main

import "math"

const maxReportPoints = 130

type curveExtreme struct {
	point livePoint
	index int
}

type curveSpan struct {
	low, high curveExtreme
}

func (s *curveSpan) add(other curveSpan) {
	if other.low.point.Load < s.low.point.Load {
		s.low = other.low
	}
	if other.high.point.Load > s.high.point.Load {
		s.high = other.high
	}
}

// Keep the extrema of successive blocks over the whole acquisition. As the
// curve grows, merge adjacent blocks to bound report size and preserve peaks.
type reportCurve struct {
	spans       []curveSpan
	width       int
	count       int
	first, last livePoint
}

func (c *reportCurve) add(p livePoint) {
	if c.count == 0 {
		c.first, c.width = p, 1
	}
	c.last = p
	sample := curveExtreme{point: p, index: c.count}
	span := curveSpan{sample, sample}
	if c.count%c.width == 0 {
		c.spans = append(c.spans, span)
	} else {
		c.spans[len(c.spans)-1].add(span)
	}
	c.count++
	if len(c.spans) == (maxReportPoints-2)/2 && c.count%c.width == 0 {
		for i := 0; i < len(c.spans); i += 2 {
			merged := c.spans[i]
			merged.add(c.spans[i+1])
			c.spans[i/2] = merged
		}
		c.spans = c.spans[:len(c.spans)/2]
		c.width *= 2
	}
}

func (c *reportCurve) points() []livePoint {
	if c.count == 0 {
		return nil
	}
	points := []livePoint{c.first}
	for _, span := range c.spans {
		earlier, later := span.low, span.high
		if later.index < earlier.index {
			earlier, later = later, earlier
		}
		if earlier.index != 0 && earlier.index != c.count-1 {
			points = append(points, earlier.point)
		}
		if later.index != earlier.index && later.index != c.count-1 {
			points = append(points, later.point)
		}
	}
	if c.count > 1 {
		points = append(points, c.last)
	}
	return points
}

func validReportCurve(points []livePoint) bool {
	if len(points) > maxReportPoints {
		return false
	}
	var previous float64
	for _, point := range points {
		if !finiteNonnegative(point.Seconds) || point.Seconds < previous || math.Abs(point.Load) > math.MaxFloat32 || math.IsNaN(point.Load) {
			return false
		}
		previous = point.Seconds
	}
	return true
}
