package notify

import (
	"regexp"
	"slices"
	"strings"
)

const (
	EventModelOnline      = "model_online"
	EventModelOffline     = "model_offline"
	EventModelPriceChange = "model_price_change"
	EventModelAdded       = "model_added"
	EventModelRemoved     = "model_removed"
	EventModelBulkChange  = "model_bulk_change"
)

const (
	TopicAllModels  = "models"
	TopicFreeModels = "free-models"
	TopicPrices     = "prices"
	topicModelPfx   = "model:"
)

const ProtocolVersion = 1

// Event is the wire envelope published on Redis and delivered to WS clients
// and web push subscribers. Data is raw facts only; clients render prose.
type Event struct {
	Id     string    `json:"id"`
	Type   string    `json:"type"`
	Ts     int64     `json:"ts"`
	Topics []string  `json:"topics"`
	Data   EventData `json:"data"`
}

type EventData struct {
	Model             string   `json:"model"`
	Free              bool     `json:"free"`
	Online            *bool    `json:"online,omitempty"`
	CheapestRatio     *float64 `json:"cheapest_ratio,omitempty"`
	PrevCheapestRatio *float64 `json:"prev_cheapest_ratio,omitempty"`
	CheapestGroup     string   `json:"cheapest_group,omitempty"`
	// Set only on EventModelBulkChange: the collapsed event type, how many
	// models it covers, and a short sample for the client to name a few.
	BulkEvent string   `json:"bulk_event,omitempty"`
	BulkCount int      `json:"bulk_count,omitempty"`
	BulkFree  int      `json:"bulk_free,omitempty"`
	Models    []string `json:"models,omitempty"`
	// Every collapsed event, between replicas only. EventsFor consumes it, so
	// it never reaches a client.
	Collapsed []EventData `json:"collapsed,omitempty"`
}

var topicRe = regexp.MustCompile(`^[A-Za-z0-9:._/\-*]{1,160}$`)

// ValidTopic accepts concrete topics and subscription patterns with at most
// one '*'. Patterns need at least 2 literal chars so a bare firehose like
// "*" or ":*" cannot be subscribed by accident.
func ValidTopic(topic string) bool {
	if !topicRe.MatchString(topic) {
		return false
	}
	if strings.Count(topic, "*") > 1 {
		return false
	}
	return len(strings.ReplaceAll(topic, "*", "")) >= 2
}

// TopicMatches reports whether subscription pattern sub matches the concrete
// topic. A single '*' matches any run of characters; no '*' means equality.
func TopicMatches(sub string, topic string) bool {
	i := strings.IndexByte(sub, '*')
	if i < 0 {
		return sub == topic
	}
	prefix, suffix := sub[:i], sub[i+1:]
	return len(topic) >= len(prefix)+len(suffix) &&
		strings.HasPrefix(topic, prefix) &&
		strings.HasSuffix(topic, suffix)
}

// AnyTopicMatches reports whether one of the subscriptions covers one of the
// event's topics.
func AnyTopicMatches(subs []string, topics []string) bool {
	return slices.ContainsFunc(subs, func(sub string) bool {
		return slices.ContainsFunc(topics, func(topic string) bool {
			return TopicMatches(sub, topic)
		})
	})
}

// SanitizeTopics filters invalid entries and caps the list at max.
func SanitizeTopics(topics []string, max int) []string {
	out := make([]string, 0, len(topics))
	seen := make(map[string]struct{}, len(topics))
	for _, t := range topics {
		if !ValidTopic(t) {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
		if len(out) >= max {
			break
		}
	}
	return out
}

func ModelTopic(model string) string {
	return topicModelPfx + model
}

func IsFreeModel(model string) bool {
	return strings.HasSuffix(strings.ToLower(model), ":free")
}

// bulkSampleSize caps the models a digest names: the payload also goes out as a
// web push, which has a hard size limit.
const bulkSampleSize = 5

// BulkData is the payload of a digest over list.
func BulkData(eventType string, list []EventData) EventData {
	models := make([]string, 0, len(list))
	freeCount := 0
	for _, d := range list {
		models = append(models, d.Model)
		if d.Free {
			freeCount++
		}
	}
	slices.Sort(models)
	return EventData{
		BulkEvent: eventType,
		BulkCount: len(list),
		BulkFree:  freeCount,
		Models:    models[:min(len(models), bulkSampleSize)],
		Free:      freeCount == len(list),
	}
}

// EventsFor returns what one watcher receives of e. A digest goes to the
// catalog-wide feeds, and whoever watches single models gets those models'
// events, or a digest of just these when a wildcard covers a whole burst.
func (e Event) EventsFor(matches func(topics []string) bool) []Event {
	collapsed := e.Data.Collapsed
	e.Data.Collapsed = nil
	var out []Event
	if matches(e.Topics) {
		out = append(out, e)
	}
	var watched []EventData
	for _, d := range collapsed {
		if matches([]string{ModelTopic(d.Model)}) {
			watched = append(watched, d)
		}
	}
	if len(watched) >= BurstThreshold() {
		if len(out) == 0 {
			digest := e
			digest.Data = BulkData(e.Data.BulkEvent, watched)
			out = append(out, digest)
		}
		return out
	}
	for _, d := range watched {
		out = append(out, Event{
			Id:     e.Id + "-" + d.Model,
			Type:   e.Data.BulkEvent,
			Ts:     e.Ts,
			Topics: TopicsFor(d.Model, e.Data.BulkEvent),
			Data:   d,
		})
	}
	return out
}

// BulkTopicsFor is the topic set for a collapsed digest. A digest covers many
// models, so it carries no per-model topic: it lands on the catalog-wide feeds
// only. EventsFor serves the watchers of single models.
func BulkTopicsFor(eventType string, anyFree bool) []string {
	topics := []string{TopicAllModels}
	if anyFree {
		topics = append(topics, TopicFreeModels)
	}
	if eventType == EventModelPriceChange {
		topics = append(topics, TopicPrices)
	}
	return topics
}

// TopicsFor assigns the server-side topic set for an event.
func TopicsFor(model string, eventType string) []string {
	topics := []string{ModelTopic(model), TopicAllModels}
	if IsFreeModel(model) {
		topics = append(topics, TopicFreeModels)
	}
	if eventType == EventModelPriceChange {
		topics = append(topics, TopicPrices)
	}
	return topics
}
