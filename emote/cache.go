package emote

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/julez-dev/chatuino/twitch/bttv"
	"github.com/julez-dev/chatuino/twitch/ffz"
	"github.com/julez-dev/chatuino/twitch/twitchapi"

	"golang.org/x/sync/errgroup"
	"resenje.org/singleflight"

	"github.com/julez-dev/chatuino/twitch/seventv"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

var ErrPartialFetch = errors.New("emote data could only be partially fetched")

// emoteProviderTimeout bounds one third-party provider during a channel refresh.
// Without it, one slow provider holds the whole refresh until the caller's
// deadline and the emotes of the providers that did answer are thrown away.
const emoteProviderTimeout = 5 * time.Second

type TwitchEmoteFetcher interface {
	GetGlobalEmotes(context.Context) (twitchapi.EmoteResponse, error)
	GetChannelEmotes(ctx context.Context, broadcaster string) (twitchapi.EmoteResponse, error)
}

type SevenTVEmoteFetcher interface {
	GetGlobalEmotes(context.Context) (seventv.EmoteResponse, error)
	GetChannelEmotes(ctx context.Context, broadcaster string) (seventv.ChannelEmoteResponse, error)
}

type BTTVEmoteFetcher interface {
	GetGlobalEmotes(context.Context) (bttv.GlobalEmoteResponse, error)
	GetChannelEmotes(ctx context.Context, broadcaster string) (bttv.UserResponse, error)
}

type FFZEmoteFetcher interface {
	GetGlobalEmotes(context.Context) ([]ffz.Emote, error)
	GetChannelEmotes(ctx context.Context, broadcaster string) ([]ffz.Emote, error)
}

type Cache struct {
	logger zerolog.Logger
	m      *sync.RWMutex

	global  EmoteSet
	channel map[string]EmoteSet
	user    map[string]EmoteSet // emoteset usable by a specific twitch ID (for exapmle subs.)

	// Emotes that were included in the emotes tag inside a twitch irc message but which are not included in the broadcasters EmoteSet.
	// This can be sub emotes from other channels for example. This is only supported for twitch.
	foreignEmotes map[string]Emote

	twitchEmotes  TwitchEmoteFetcher
	sevenTVEmotes SevenTVEmoteFetcher
	bttvEmotes    BTTVEmoteFetcher
	ffzEmotes     FFZEmoteFetcher

	// Shared fetches stay alive while at least one caller is waiting.
	single          *singleflight.Group[string, EmoteSet]
	channelsFetched map[string]struct{}
	globalFetched   bool
}

func NewCache(logger zerolog.Logger, twitchEmotes TwitchEmoteFetcher, sevenTVEmotes SevenTVEmoteFetcher, bttvEmotes BTTVEmoteFetcher, ffzEmotes FFZEmoteFetcher) *Cache {
	return &Cache{
		logger:          logger,
		m:               &sync.RWMutex{},
		channel:         map[string]EmoteSet{},
		twitchEmotes:    twitchEmotes,
		sevenTVEmotes:   sevenTVEmotes,
		bttvEmotes:      bttvEmotes,
		ffzEmotes:       ffzEmotes,
		single:          &singleflight.Group[string, EmoteSet]{},
		channelsFetched: map[string]struct{}{},
		user:            map[string]EmoteSet{},
		foreignEmotes:   map[string]Emote{},
	}
}

// notFoundError is implemented by the third-party API errors. A channel without
// emotes on a provider answers 404, which is a normal result rather than a failure.
type notFoundError interface {
	IsNotFound() bool
}

// isNotFound reports whether a provider answered "this channel has no emotes here".
func isNotFound(err error) bool {
	var notFound notFoundError

	return errors.As(err, &notFound) && notFound.IsNotFound()
}

// RefreshLocal refreshes the local emote cache for a specific channel. A failing or
// slow 3rd party API costs only its own emotes: the rest is cached and an
// ErrPartialFetch is returned. Nothing is cached when the refresh as a whole ran out
// of time before any provider answered.
func (s *Cache) RefreshLocal(ctx context.Context, channelID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	s.m.RLock()
	if _, isCached := s.channelsFetched[channelID]; isCached {
		s.m.RUnlock()
		return nil
	}
	s.m.RUnlock()

	set, _, err := s.single.Do(ctx, "channel"+channelID, func(ctx context.Context) (EmoteSet, error) {
		var (
			ttvResp  twitchapi.EmoteResponse
			stvResp  seventv.ChannelEmoteResponse
			bttvResp bttv.UserResponse
			ffzResp  []ffz.Emote

			fetchErrs  error
			errSevenTV error // routine will not cancel when 3rd party fails
			errBTTV    error
			errFFZ     error
		)

		group, ctx := errgroup.WithContext(ctx)

		group.Go(func() error {
			ctx, cancel := context.WithTimeout(ctx, emoteProviderTimeout)
			defer cancel()

			resp, err := s.twitchEmotes.GetChannelEmotes(ctx, channelID)
			if err != nil {
				return err
			}

			ttvResp = resp

			return nil
		})

		group.Go(func() error {
			ctx, cancel := context.WithTimeout(ctx, emoteProviderTimeout)
			defer cancel()

			resp, err := s.sevenTVEmotes.GetChannelEmotes(ctx, channelID)
			if isNotFound(err) {
				// The channel simply has no emotes on this provider.
				return nil
			}

			if err != nil {
				s.logger.Warn().Str("channel_id", channelID).Err(err).Msg("could not fetch 7TV emotes")
				errSevenTV = fmt.Errorf("could not fetch 7TV emotes: %w", err)
				return nil
			}

			stvResp = resp

			return nil
		})

		group.Go(func() error {
			ctx, cancel := context.WithTimeout(ctx, emoteProviderTimeout)
			defer cancel()

			resp, err := s.bttvEmotes.GetChannelEmotes(ctx, channelID)
			if isNotFound(err) {
				// The channel simply has no emotes on this provider.
				return nil
			}

			if err != nil {
				s.logger.Warn().Str("channel_id", channelID).Err(err).Msg("could not fetch BTTV emotes")
				errBTTV = fmt.Errorf("could not fetch BTTV emotes: %w", err)
				return nil
			}

			bttvResp = resp

			return nil
		})

		group.Go(func() error {
			ctx, cancel := context.WithTimeout(ctx, emoteProviderTimeout)
			defer cancel()

			resp, err := s.ffzEmotes.GetChannelEmotes(ctx, channelID)
			if isNotFound(err) {
				// The channel simply has no emotes on this provider.
				return nil
			}

			if err != nil {
				s.logger.Warn().Str("channel_id", channelID).Err(err).Msg("could not fetch FFZ emotes")
				errFFZ = fmt.Errorf("could not fetch FFZ emotes: %w", err)
				return nil
			}

			ffzResp = resp

			return nil
		})

		if err := group.Wait(); err != nil {
			return nil, err
		}

		fetchErrs = errors.Join(errSevenTV, errBTTV, errFFZ)

		emoteSet := make(EmoteSet, 0, len(ttvResp.Data)+len(stvResp.EmoteSet.Emotes)+len(bttvResp.ChannelEmotes)+len(ffzResp))

		for _, ttvEmote := range ttvResp.Data {
			animated := slices.Contains(ttvEmote.Format, "animated")
			emoteSet = append(emoteSet, Emote{
				ID:           ttvEmote.ID,
				Text:         ttvEmote.Name,
				Platform:     Twitch,
				URL:          twitchEmoteURL(ttvEmote.ID, animated),
				IsAnimated:   animated,
				TTVEmoteType: ttvEmote.EmoteType,
			})
		}

		for _, stvEmote := range stvResp.EmoteSet.Emotes {
			filename := pickSevenTVFile(stvEmote.Data.Animated, stvEmote.Data.Host.Files)
			url := fmt.Sprintf("%s/%s", stvEmote.Data.Host.URL, filename)
			url, _ = strings.CutPrefix(url, "//")
			url = "https://" + url

			emoteSet = append(emoteSet, Emote{
				ID:         stvEmote.ID,
				Text:       stvEmote.Name,
				Platform:   SevenTV,
				IsAnimated: stvEmote.Data.Animated,
				URL:        url,
			})
		}

		for _, bttvEmote := range bttvResp.ChannelEmotes {
			emoteSet = append(emoteSet, Emote{
				ID:         bttvEmote.ID,
				Text:       bttvEmote.Code,
				IsAnimated: bttvEmote.Animated,
				Format:     bttvEmote.ImageType,
				Platform:   BTTV,
				URL:        bttvEmoteURL(bttvEmote.ID, bttvEmote.Animated),
			})
		}

		for _, bttvEmote := range bttvResp.SharedEmotes {
			emoteSet = append(emoteSet, Emote{
				ID:         bttvEmote.ID,
				Text:       bttvEmote.Code,
				IsAnimated: bttvEmote.Animated,
				Format:     bttvEmote.ImageType,
				Platform:   BTTV,
				URL:        bttvEmoteURL(bttvEmote.ID, bttvEmote.Animated),
			})
		}

		for _, ffzEmote := range ffzResp {
			if ffzEmote.Modifier {
				continue
			}

			emoteSet = append(emoteSet, Emote{
				ID:       strconv.Itoa(ffzEmote.ID),
				Text:     ffzEmote.Name,
				Platform: FFZ,
				URL:      ffzEmoteURL(ffzEmote),
			})
		}

		if fetchErrs != nil {
			return emoteSet, fmt.Errorf("%w: %w", ErrPartialFetch, fetchErrs)
		}

		return emoteSet, nil
	})

	switch {
	case err == nil, errors.Is(err, ErrPartialFetch):
		// Somebody answered, so what they returned is worth keeping.
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		// Nothing arrived in time, so there is nothing to cache. Emote data is
		// cosmetic: report the timeout as a partial fetch so a tab degrades to
		// missing emotes instead of rendering an error over the whole chat.
		return fmt.Errorf("%w: %w", ErrPartialFetch, err)
	default:
		return err
	}

	s.m.Lock()
	defer s.m.Unlock()

	s.channelsFetched[channelID] = struct{}{}
	s.channel[channelID] = set

	return err
}

func (s *Cache) RefreshGlobal(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	s.m.RLock()
	if s.globalFetched {
		s.m.RUnlock()
		return nil
	}
	s.m.RUnlock()

	set, shared, err := s.single.Do(ctx, "global", func(ctx context.Context) (EmoteSet, error) {
		group, ctx := errgroup.WithContext(ctx)

		var (
			ttvResp  twitchapi.EmoteResponse
			stvResp  seventv.EmoteResponse
			bttvResp bttv.GlobalEmoteResponse
			ffzResp  []ffz.Emote
		)

		group.Go(func() error {
			resp, err := s.twitchEmotes.GetGlobalEmotes(ctx)
			if err != nil {
				return err
			}

			ttvResp = resp
			return nil
		})

		group.Go(func() error {
			resp, err := s.sevenTVEmotes.GetGlobalEmotes(ctx)
			if err != nil {
				s.logger.Error().Err(err).Msg("could not fetch 7TV global emotes")
				return nil
			}

			stvResp = resp
			return nil
		})

		group.Go(func() error {
			resp, err := s.bttvEmotes.GetGlobalEmotes(ctx)
			if err != nil {
				s.logger.Error().Err(err).Msg("could not fetch BTTV global emotes")
				return nil
			}

			bttvResp = resp
			return nil
		})

		group.Go(func() error {
			resp, err := s.ffzEmotes.GetGlobalEmotes(ctx)
			if err != nil {
				s.logger.Error().Err(err).Msg("could not fetch FFZ global emotes")
				return nil
			}

			ffzResp = resp
			return nil
		})

		if err := group.Wait(); err != nil {
			return nil, err
		}

		emoteSet := make(EmoteSet, 0, len(ttvResp.Data)+len(stvResp.Emotes)+len(bttvResp)+len(ffzResp))
		for _, ttvEmote := range ttvResp.Data {
			animated := slices.Contains(ttvEmote.Format, "animated")
			emoteSet = append(emoteSet, Emote{
				ID:           ttvEmote.ID,
				Text:         ttvEmote.Name,
				Platform:     Twitch,
				URL:          twitchEmoteURL(ttvEmote.ID, animated),
				IsAnimated:   animated,
				TTVEmoteType: ttvEmote.EmoteType,
			})
		}

		for _, stvEmote := range stvResp.Emotes {
			filename := pickSevenTVFile(stvEmote.Data.Animated, stvEmote.Data.Host.Files)
			url := fmt.Sprintf("%s/%s", stvEmote.Data.Host.URL, filename)
			url, _ = strings.CutPrefix(url, "//")
			url = "https://" + url

			emoteSet = append(emoteSet, Emote{
				ID:         stvEmote.ID,
				Text:       stvEmote.Name,
				IsAnimated: stvEmote.Data.Animated,
				Platform:   SevenTV,
				URL:        url,
			})
		}

		for _, bttvEmote := range bttvResp {
			emoteSet = append(emoteSet, Emote{
				ID:         bttvEmote.ID,
				Text:       bttvEmote.Code,
				Platform:   BTTV,
				IsAnimated: bttvEmote.Animated,
				Format:     bttvEmote.ImageType,
				URL:        bttvEmoteURL(bttvEmote.ID, bttvEmote.Animated),
			})
		}

		for _, ffzEmote := range ffzResp {
			if ffzEmote.Modifier {
				continue
			}

			emoteSet = append(emoteSet, Emote{
				ID:       strconv.Itoa(ffzEmote.ID),
				Text:     ffzEmote.Name,
				Platform: FFZ,
				URL:      ffzEmoteURL(ffzEmote),
			})
		}

		return emoteSet, nil
	})

	if err != nil {
		return err
	}

	log.Logger.Info().Bool("shared", shared).Msg("refreshed global emote set channel")

	s.m.Lock()
	defer s.m.Unlock()
	s.globalFetched = true
	s.global = set

	return nil
}

// GetAllForChannel retrieves all emotes for a specific user.
func (s *Cache) GetAllForChannel(id string) EmoteSet {
	s.m.RLock()
	defer s.m.RUnlock()

	userEmotes := s.channel[id]
	data := make(EmoteSet, 0, len(s.global)+len(userEmotes))

	data = append(data, userEmotes...)
	data = append(data, s.global...)

	return data
}

func (s *Cache) GetAll() EmoteSet {
	s.m.RLock()
	defer s.m.RUnlock()

	var lenUserEmotes int
	for _, lc := range s.channel {
		lenUserEmotes += len(lc)
	}

	fmtEmoteKey := func(e Emote) string {
		return fmt.Sprintf("%s.%s", e.Platform.String(), e.ID)
	}

	unique := make(map[string]Emote, len(s.global)+lenUserEmotes)

	for _, emotes := range s.channel {
		for _, e := range emotes {
			unique[fmtEmoteKey(e)] = e
		}
	}

	for _, e := range s.global {
		unique[fmtEmoteKey(e)] = e
	}

	set := make(EmoteSet, 0, len(unique))

	for _, e := range unique {
		set = append(set, e)
	}

	return set
}

func (s *Cache) GetByTextAllChannels(text string) (Emote, bool) {
	s.m.RLock()
	defer s.m.RUnlock()

	if emote, ok := s.global.GetByText(text); ok {
		return emote, true
	}

	for _, channelSet := range s.channel {
		if emote, ok := channelSet.GetByText(text); ok {
			return emote, true
		}
	}

	for _, userSet := range s.user {
		if emote, ok := userSet.GetByText(text); ok {
			return emote, true
		}
	}

	if emote, ok := s.foreignEmotes[text]; ok {
		return emote, true
	}

	return Emote{}, false
}

func (s *Cache) GetByText(channelID, text string) (Emote, bool) {
	s.m.RLock()
	defer s.m.RUnlock()

	if emote, ok := s.global.GetByText(text); ok {
		return emote, true
	}

	for _, userSet := range s.user {
		if emote, ok := userSet.GetByText(text); ok {
			return emote, true
		}
	}

	channelSet, ok := s.channel[channelID]

	if !ok {
		return Emote{}, false
	}

	if emote, ok := channelSet.GetByText(text); ok {
		return emote, true
	}

	return Emote{}, false
}

func (s *Cache) AllEmotesUsableByUser(userID string) []Emote {
	s.m.RLock()
	defer s.m.RUnlock()

	copied := make([]Emote, len(s.user[userID]), len(s.user[userID])+len(s.global))
	copy(copied, s.user[userID])
	copied = append(copied, s.global...)
	return copied
}

func (s *Cache) RemoveEmoteSetForChannel(channelID string) {
	s.m.Lock()
	defer s.m.Unlock()

	delete(s.channel, channelID)
	delete(s.channelsFetched, channelID)
}

func (s *Cache) AddUserEmotes(userID string, emotes []Emote) {
	s.m.Lock()
	defer s.m.Unlock()

	log.Logger.Info().Str("user-id", userID).Msg("added emote for user to storage")
	s.user[userID] = append(s.user[userID], emotes...)
}

func (s *Cache) LoadSetForeignEmote(emoteID, emoteText string) Emote {
	s.m.RLock()

	// emote was already added, reuse
	if e, ok := s.foreignEmotes[emoteText]; ok {
		s.m.RUnlock()
		return e
	}
	s.m.RUnlock()

	// fake new emote entry, since we can't ask the API for a single emote, but also can't infer
	// the channelID or the channel name of a sub emote.
	// Use default format — animated URL returns 404 for static emotes.
	e := Emote{
		ID:       emoteID,
		Text:     emoteText,
		Platform: Twitch, // only supported by twitch
		URL:      twitchEmoteURL(emoteID, false),
	}

	s.m.Lock()
	defer s.m.Unlock()
	s.foreignEmotes[emoteText] = e

	return e
}

// twitchEmoteURL returns the Twitch CDN URL for an emote.
// Animated emotes use the "animated" format, static emotes use "default".
func twitchEmoteURL(id string, animated bool) string {
	format := "default"
	if animated {
		format = "animated"
	}
	return fmt.Sprintf("https://static-cdn.jtvnw.net/emoticons/v2/%s/%s/light/1.0", id, format)
}

// bttvEmoteURL returns the BTTV CDN URL for an emote.
// Animated emotes use gif, static emotes use png.
func bttvEmoteURL(id string, animated bool) string {
	if animated {
		return fmt.Sprintf("https://cdn.betterttv.net/emote/%s/1x.gif", id)
	}
	return fmt.Sprintf("https://cdn.betterttv.net/emote/%s/1x.png", id)
}

// ffzEmoteURL returns the FFZ CDN URL for an emote.
// Prefers the URL from the API response (urls["1"]), falls back to CDN pattern.
func ffzEmoteURL(emote ffz.Emote) string {
	if url, ok := emote.URLs["1"]; ok {
		return url
	}
	return fmt.Sprintf("https://cdn.frankerfacez.com/emote/%d/1", emote.ID)
}

// pickSevenTVFile selects the 1x file to download.
//
// Animated emotes use the smallest of gif, webp and avif, by the sizes the 7TV
// API reports. All three decode in pure Go, and no format is reliably smallest:
// across 867 animated emotes avif was smallest for about 60% and gif still won
// for many small ones. Size matters because 7TV's CDN can serve as slowly as
// ~20 KB/s, where a 770 KB gif takes over half a minute and its 390 KB avif half
// that. When the API omits sizes, the order is gif > avif > webp as before.
//
// Static emotes prefer png > avif > webp.
func pickSevenTVFile(animated bool, files []seventv.Files) string {
	if animated {
		if name := smallestSevenTVFile(files, "1x.gif", "1x.webp", "1x.avif"); name != "" {
			return name
		}
		return pickSevenTVFileByOrder(files, "1x.gif", "1x.avif", "1x.webp")
	}

	return pickSevenTVFileByOrder(files, "1x.png", "1x.avif", "1x.webp")
}

// smallestSevenTVFile returns the smallest of the named files, or "" when none
// of them is listed with a size.
func smallestSevenTVFile(files []seventv.Files, names ...string) string {
	var (
		best     string
		bestSize int
	)
	for _, f := range files {
		if f.Size <= 0 || !slices.Contains(names, f.Name) {
			continue
		}
		if best == "" || f.Size < bestSize {
			best, bestSize = f.Name, f.Size
		}
	}

	return best
}

// pickSevenTVFileByOrder returns the first listed of names, in order of
// preference, or else any 1x file.
func pickSevenTVFileByOrder(files []seventv.Files, names ...string) string {
	for _, name := range names {
		for _, f := range files {
			if f.Name == name {
				return name
			}
		}
	}

	// last resort: return first 1x file found
	for _, f := range files {
		if strings.HasPrefix(f.Name, "1x") {
			return f.Name
		}
	}
	return ""
}
