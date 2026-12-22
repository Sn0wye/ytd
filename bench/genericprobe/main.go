// Command genericprobe prints, as JSON, what the generic extractor finds at
// a URL without downloading it. See bench/coverage.py.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/Sn0wye/ytd/pkg/generic"
)

type report struct {
	OK       bool    `json:"ok"`
	Err      string  `json:"err,omitempty"`
	Title    string  `json:"title,omitempty"`
	Entries  int     `json:"entries"`
	YouTube  string  `json:"youtube,omitempty"`
	Formats  int     `json:"formats"`
	Best     string  `json:"best,omitempty"`
	URL      string  `json:"url,omitempty"`
	Duration float64 `json:"duration,omitempty"`
	Seconds  float64 `json:"seconds"`
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: genericprobe URL")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
	defer cancel()
	start := time.Now()
	r := find(ctx, os.Args[1])
	r.Seconds = time.Since(start).Seconds()
	json.NewEncoder(os.Stdout).Encode(r)
}

func find(ctx context.Context, url string) (r report) {
	c := generic.NewClient(8)
	page, err := c.Find(ctx, url)
	if err != nil {
		r.Err = err.Error()
		return r
	}
	r.Entries = len(page.Entries)
	m, err := c.Media(ctx, page.Entries[0])
	if err != nil {
		r.Err = err.Error()
		return r
	}
	r.OK, r.Title, r.YouTube, r.Formats, r.Duration = true, m.Title, m.YouTube, len(m.Formats), m.Duration.Seconds()
	best := append(m.VideoFormats(), m.AudioFormats()...)
	if len(best) > 0 {
		f := best[0]
		r.Best, r.URL = f.Resolution()+" "+f.Ext, f.File+f.HLS
	}
	return r
}
