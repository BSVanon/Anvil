package goodneighbour

import "time"

const refusalMinimumRefusals = 20

type trafficMinute struct {
	minute   int64
	sends    uint64
	refusals uint64
}

type hostTraffic struct {
	minutes [60]trafficMinute
}

func (s *State) recordSendLocked(host string) {
	bucket := s.trafficBucketLocked(host)
	bucket.sends++
}

func (s *State) recordRefusalLocked(host string) {
	bucket := s.trafficBucketLocked(host)
	bucket.refusals++
}

func (s *State) trafficBucketLocked(host string) *trafficMinute {
	traffic := s.traffic[host]
	if traffic == nil {
		traffic = &hostTraffic{}
		s.traffic[host] = traffic
	}
	minute := s.now().UTC().Truncate(time.Minute).Unix() / 60
	index := int(minute % int64(len(traffic.minutes)))
	bucket := &traffic.minutes[index]
	if bucket.minute != minute {
		*bucket = trafficMinute{minute: minute}
	}
	return bucket
}

func (s *State) trafficTotalsLocked(host string) (sends, refusals uint64) {
	traffic := s.traffic[host]
	if traffic == nil {
		return 0, 0
	}
	current := s.now().UTC().Truncate(time.Minute).Unix() / 60
	oldest := current - int64(len(traffic.minutes)) + 1
	for _, bucket := range traffic.minutes {
		if bucket.minute >= oldest && bucket.minute <= current {
			sends += bucket.sends
			refusals += bucket.refusals
		}
	}
	return sends, refusals
}

func refusalAlert(sends, refusals uint64, percent int) bool {
	return percent > 0 && refusals >= refusalMinimumRefusals && refusals*100 >= sends*uint64(percent)
}
