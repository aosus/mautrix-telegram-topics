// mautrix-telegram - A Matrix-Telegram puppeting bridge.
// Copyright (C) 2025 Sumner Evans
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
)

const topicLinkUsage = "Usage:\n\n" +
	"* $cmdprefix topic-link [login ID] <forum chat ID> <topic ID>\n" +
	"* $cmdprefix topic-link [login ID] <forum chat ID> existing <topic ID>\n" +
	"* $cmdprefix topic-link [login ID] <forum chat ID> new [topic title]\n" +
	"* $cmdprefix topic-link [login ID] <topic portal ID>\n\n" +
	"Forum chat IDs can be bridge portal IDs like `channel:123456`, topic portal IDs like `channel:123456:42`, or raw Telegram channel IDs.\n\n" +
	"If no topic title is given for `new`, the command uses the current Matrix room name.\n\n" +
	"Flags:\n\n" +
	"* `--overwrite` - Replace an existing Matrix room bound to that topic.\n" +
	"* `--ignore-permissions` - Skip checking whether the bridge bot can send `m.bridge`.\n\n" +
	"This command is intended for one-time setup."

var topicLinkFakeEvtPlumb = event.Type{Type: "fi.mau.bridge.plumb", Class: event.StateEventType}

var cmdTopicLink = &commands.FullHandler{
	Func: fnTopicLink,
	Name: "topic-link",
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "Link this Matrix room to a Telegram forum topic",
		Args:        "[_login ID_] <_forum chat ID_> <_topic ID_|new [_title..._]>",
	},
	RequiresLogin:      true,
	RequiresEventLevel: event.StateBridge,
}

type topicLinkFlags struct {
	AllowOverwrite   bool
	IgnorePermission bool
}

func fnTopicLink(ce *commands.Event) {
	if !canTopicLink(ce) {
		ce.Reply("You don't have permission to bridge this room")
		return
	} else if topicLinkAlreadyBridged(ce) {
		return
	}

	login, args := getTopicLinkLogin(ce)
	if login == nil {
		return
	}

	flags, args, err := parseTopicLinkFlags(args)
	if err != nil {
		ce.Reply("%v\n\n%s", err, topicLinkUsage)
		return
	} else if len(args) == 0 {
		ce.Reply(topicLinkUsage)
		return
	}

	if !flags.IgnorePermission {
		pls, err := ce.Bridge.Matrix.GetPowerLevels(ce.Ctx, ce.RoomID)
		if err != nil {
			ce.Log.Err(err).Msg("Failed to get power levels for topic-link")
			ce.Reply("Failed to check power levels in room: %v", err)
			return
		} else if pls.GetUserLevel(ce.Bot.GetMXID()) < pls.GetEventLevel(event.StateBridge) {
			ce.Reply("I don't have sufficient permissions for `m.bridge` events. Adjust power levels or use the `--ignore-permissions` flag to ignore.")
			return
		}
	}

	tc := login.Client.(*TelegramClient)
	portalKey, updates, createdPortal, err := tc.resolveTopicLinkTarget(ce, args)
	if err != nil {
		ce.Reply("Failed to resolve topic target: %v", err)
		return
	}

	portal, err := ce.Bridge.GetPortalByKey(ce.Ctx, portalKey)
	if err != nil {
		ce.Log.Err(err).Str("portal_id", string(portalKey.ID)).Msg("Failed to create or load topic portal")
		ce.Reply("Failed to create or load topic portal: %v", err)
		return
	}
	err = tc.plumbTopicLinkTarget(ce, login, portal, flags)
	if err != nil {
		if createdPortal {
			cleanupErr := portal.Delete(ce.Ctx)
			if cleanupErr != nil {
				ce.Log.Err(cleanupErr).Str("portal_id", string(portal.ID)).Msg("Failed to delete topic portal after failed topic-link")
			}
		}
		ce.Reply("Failed to link room: %v", err)
		return
	}

	if updates != nil {
		err = tc.dispatcher.Handle(ce.Ctx, updates)
		if err != nil {
			ce.Log.Err(err).Str("portal_id", string(portal.ID)).Msg("Failed to handle updates after topic-link")
			ce.Reply("Linked the room to %s on %s, but failed to process Telegram updates from topic creation: %v", format.SafeMarkdownCode(portal.ID), ce.Bridge.Network.GetName().DisplayName, err)
			return
		}
	}

	ce.Reply("Successfully linked this room to %s on %s", format.SafeMarkdownCode(portal.ID), ce.Bridge.Network.GetName().DisplayName)
}

func canTopicLink(ce *commands.Event) bool {
	return ce.User.Permissions.ManageRelay &&
		(ce.User.Permissions.Admin || topicLinkHasRoomPermissions(ce, ce.RoomID, topicLinkFakeEvtPlumb))
}

func topicLinkHasRoomPermissions(ce *commands.Event, roomID id.RoomID, evtType event.Type) bool {
	levels, err := ce.Bridge.Matrix.GetPowerLevels(ce.Ctx, roomID)
	if err != nil {
		ce.Log.Err(err).Msg("Failed to check room power levels for topic-link")
		return false
	}
	return levels.GetUserLevel(ce.User.MXID) >= levels.GetEventLevel(evtType)
}

func topicLinkAlreadyBridged(ce *commands.Event) bool {
	if ce.Portal == nil {
		return false
	}
	var receiver string
	if ce.Portal.Receiver != "" {
		receiver = fmt.Sprintf(" (receiver: %s)", format.SafeMarkdownCode(ce.Portal.Receiver))
	}
	ce.Reply("This room is already bridged to %s%s on %s", format.SafeMarkdownCode(ce.Portal.ID), receiver, ce.Bridge.Network.GetName().DisplayName)
	return true
}

func getTopicLinkLogin(ce *commands.Event) (*bridgev2.UserLogin, []string) {
	args := ce.Args
	if len(args) > 0 {
		targetLogin := ce.Bridge.GetCachedUserLoginByID(networkid.UserLoginID(args[0]))
		if targetLogin != nil && targetLogin.UserMXID == ce.User.MXID {
			if !targetLogin.Client.IsLoggedIn() {
				ce.Reply("Login %s is not logged in", format.SafeMarkdownCode(targetLogin.ID))
				return nil, nil
			}
			return targetLogin, args[1:]
		}
	}
	login := ce.User.GetDefaultLogin()
	if login == nil {
		ce.Reply("You're not logged in")
		return nil, nil
	} else if !login.Client.IsLoggedIn() {
		ce.Reply("Login %s is not logged in", format.SafeMarkdownCode(login.ID))
		return nil, nil
	}
	return login, args
}

func parseTopicLinkFlags(args []string) (topicLinkFlags, []string, error) {
	var flags topicLinkFlags
	remaining := make([]string, 0, len(args))
	for _, arg := range args {
		switch strings.ToLower(arg) {
		case "--overwrite":
			flags.AllowOverwrite = true
		case "--ignore-permissions":
			flags.IgnorePermission = true
		default:
			if strings.HasPrefix(arg, "--") {
				return topicLinkFlags{}, nil, fmt.Errorf("unknown flag %s", format.SafeMarkdownCode(arg))
			}
			remaining = append(remaining, arg)
		}
	}
	return flags, remaining, nil
}

func (tc *TelegramClient) resolveTopicLinkTarget(ce *commands.Event, args []string) (networkid.PortalKey, tg.UpdatesClass, bool, error) {
	if len(args) == 1 {
		channelID, topicID, err := parseTopicPortalIDArg(args[0])
		if err != nil {
			return networkid.PortalKey{}, nil, false, err
		}
		inputPeer, _, err := tc.getTopicLinkForumPeer(ce.Ctx, strconv.FormatInt(channelID, 10))
		if err != nil {
			return networkid.PortalKey{}, nil, false, err
		}
		err = tc.ensureForumTopicExists(ce.Ctx, inputPeer, channelID, topicID)
		if err != nil {
			return networkid.PortalKey{}, nil, false, err
		}
		portalKey, created, err := tc.ensureTopicPortal(ce.Ctx, channelID, topicID)
		return portalKey, nil, created, err
	}

	inputPeer, channel, err := tc.getTopicLinkForumPeer(ce.Ctx, args[0])
	if err != nil {
		return networkid.PortalKey{}, nil, false, err
	}

	switch strings.ToLower(args[1]) {
	case "new":
		title := strings.Join(args[2:], " ")
		if title == "" {
			title = getTopicLinkMatrixRoomName(ce)
		}
		if title == "" {
			return networkid.PortalKey{}, nil, false, fmt.Errorf("no topic title provided and current Matrix room has no name")
		}
		updates, topicID, err := tc.createTopicForLink(ce.Ctx, inputPeer, channel.ID, title)
		if err != nil {
			return networkid.PortalKey{}, nil, false, err
		}
		portalKey, created, err := tc.ensureTopicPortal(ce.Ctx, channel.ID, topicID)
		return portalKey, updates, created, err
	case "existing":
		if len(args) != 3 {
			return networkid.PortalKey{}, nil, false, fmt.Errorf("existing topics require exactly one topic ID")
		}
		topicID, err := parseTopicIDArg(args[2])
		if err != nil {
			return networkid.PortalKey{}, nil, false, err
		}
		err = tc.ensureForumTopicExists(ce.Ctx, inputPeer, channel.ID, topicID)
		if err != nil {
			return networkid.PortalKey{}, nil, false, err
		}
		portalKey, created, err := tc.ensureTopicPortal(ce.Ctx, channel.ID, topicID)
		return portalKey, nil, created, err
	default:
		if len(args) != 2 {
			return networkid.PortalKey{}, nil, false, fmt.Errorf("too many arguments for existing topic target")
		}
		topicID, err := parseTopicIDArg(args[1])
		if err != nil {
			return networkid.PortalKey{}, nil, false, err
		}
		err = tc.ensureForumTopicExists(ce.Ctx, inputPeer, channel.ID, topicID)
		if err != nil {
			return networkid.PortalKey{}, nil, false, err
		}
		portalKey, created, err := tc.ensureTopicPortal(ce.Ctx, channel.ID, topicID)
		return portalKey, nil, created, err
	}
}

func parseTopicPortalIDArg(arg string) (int64, int, error) {
	if strings.Count(arg, ":") != 2 {
		return 0, 0, fmt.Errorf("topic portal ID must look like %s", format.SafeMarkdownCode("channel:<chat_id>:<topic_id>"))
	}
	peerType, channelID, topicID, err := ids.ParsePortalID(networkid.PortalID(arg))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid topic portal ID %s", format.SafeMarkdownCode(arg))
	} else if peerType != ids.PeerTypeChannel || topicID <= 0 {
		return 0, 0, fmt.Errorf("topic portal ID must look like %s", format.SafeMarkdownCode("channel:<chat_id>:<topic_id>"))
	}
	return channelID, topicID, nil
}

func parseTopicIDArg(arg string) (int, error) {
	topicID, err := strconv.Atoi(arg)
	if err != nil || topicID <= 0 {
		return 0, fmt.Errorf("invalid topic ID %s", format.SafeMarkdownCode(arg))
	}
	return topicID, nil
}

func parseTopicLinkChannelIDArg(arg string) (int64, error) {
	if strings.Contains(arg, ":") {
		if strings.Count(arg, ":") != 1 && strings.Count(arg, ":") != 2 {
			return 0, fmt.Errorf("invalid forum chat ID %s", format.SafeMarkdownCode(arg))
		}
		if peerType, channelID, _, err := ids.ParsePortalID(networkid.PortalID(arg)); err == nil {
			if peerType != ids.PeerTypeChannel {
				return 0, fmt.Errorf("forum chat ID must point to a Telegram channel/supergroup")
			}
			return channelID, nil
		}
	}
	if strings.HasPrefix(arg, "-100") {
		arg = strings.TrimPrefix(arg, "-100")
	}
	channelID, err := strconv.ParseInt(arg, 10, 64)
	if err != nil || channelID <= 0 {
		return 0, fmt.Errorf("invalid forum chat ID %s", format.SafeMarkdownCode(arg))
	}
	return channelID, nil
}

func getTopicLinkMatrixRoomName(ce *commands.Event) string {
	stateProvider, ok := ce.Bridge.Matrix.(bridgev2.MatrixConnectorWithArbitraryRoomState)
	if !ok {
		return ""
	}
	evt, err := stateProvider.GetStateEvent(ce.Ctx, ce.RoomID, event.StateRoomName, "")
	if err != nil {
		ce.Log.Warn().Err(err).Msg("Failed to get room name for topic-link")
		return ""
	} else if evt == nil {
		return ""
	}
	content, _ := evt.Content.Parsed.(*event.RoomNameEventContent)
	if content == nil {
		return ""
	}
	return strings.TrimSpace(content.Name)
}

func (tc *TelegramClient) getTopicLinkForumPeer(ctx context.Context, arg string) (*tg.InputPeerChannel, *tg.Channel, error) {
	channelID, err := parseTopicLinkChannelIDArg(arg)
	if err != nil {
		return nil, nil, err
	}
	accessHash, err := tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeChannel, channelID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get access hash for forum chat %d: %w (try syncing chats or opening an existing bridge portal for that chat first)", channelID, err)
	}
	chats, err := APICallWithOnlyChatUpdates(ctx, tc, func() (tg.MessagesChatsClass, error) {
		return tc.client.API().ChannelsGetChannels(ctx, []tg.InputChannelClass{
			&tg.InputChannel{ChannelID: channelID, AccessHash: accessHash},
		})
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to fetch forum chat %d: %w", channelID, err)
	}
	for _, chat := range chats.GetChats() {
		channel, ok := chat.(*tg.Channel)
		if !ok || channel.ID != channelID {
			continue
		}
		if channel.Left {
			return nil, nil, fmt.Errorf("you are no longer a member of forum chat %d", channelID)
		} else if !channel.Forum {
			return nil, nil, fmt.Errorf("chat %d is not a Telegram forum", channelID)
		}
		return &tg.InputPeerChannel{ChannelID: channelID, AccessHash: accessHash}, channel, nil
	}
	return nil, nil, fmt.Errorf("forum chat %d was not returned by Telegram", channelID)
}

func (tc *TelegramClient) ensureForumTopicExists(ctx context.Context, inputPeer *tg.InputPeerChannel, channelID int64, topicID int) error {
	resp, err := APICallWithUpdates(ctx, tc, func() (*tg.MessagesForumTopics, error) {
		return tc.client.API().MessagesGetForumTopicsByID(ctx, &tg.MessagesGetForumTopicsByIDRequest{
			Peer:   inputPeer,
			Topics: []int{topicID},
		})
	})
	if err != nil {
		return fmt.Errorf("failed to fetch forum topic %d: %w", topicID, err)
	}
	_, _, err = getTopicInfoFromResponse(resp, channelID, topicID)
	if err != nil {
		return fmt.Errorf("forum topic %d not found in chat %d: %w", topicID, channelID, err)
	}
	return nil
}

func (tc *TelegramClient) ensureTopicPortal(ctx context.Context, channelID int64, topicID int) (networkid.PortalKey, bool, error) {
	portalKey := tc.makePortalKeyFromID(ids.PeerTypeChannel, channelID, topicID)
	existingPortal, err := tc.main.Bridge.GetExistingPortalByKey(ctx, portalKey)
	if err != nil {
		return networkid.PortalKey{}, false, fmt.Errorf("failed to check for existing topic portal row: %w", err)
	}
	err = tc.main.Store.Topic.Add(ctx, channelID, topicID)
	if err != nil {
		return networkid.PortalKey{}, false, fmt.Errorf("failed to store topic ID %d: %w", topicID, err)
	}
	_, err = tc.main.Bridge.GetPortalByKey(ctx, portalKey)
	if err != nil {
		return networkid.PortalKey{}, false, fmt.Errorf("failed to create topic portal row: %w", err)
	}
	return portalKey, existingPortal == nil, nil
}

func (tc *TelegramClient) plumbTopicLinkTarget(ce *commands.Event, login *bridgev2.UserLogin, portal *bridgev2.Portal, flags topicLinkFlags) error {
	if portal.MXID != "" {
		if !flags.AllowOverwrite {
			return fmt.Errorf("that topic is already bridged to [%s](%s). Use `--overwrite` to delete the existing room", portal.Name, portal.MXID.URI().MatrixToURL())
		}
		canOverwrite := ce.User.Permissions.Admin || topicLinkHasRoomPermissions(ce, portal.MXID, topicLinkFakeEvtPlumb)
		if !canOverwrite {
			return fmt.Errorf("that topic is already bridged to another room, and you don't have permission to delete it")
		}
	}
	info, err := login.Client.GetChatInfo(ce.Ctx, portal)
	if err != nil {
		return fmt.Errorf("failed to get chat info: %w", err)
	} else if info == nil {
		return fmt.Errorf("chat info not found")
	}
	err = portal.UpdateMatrixRoomID(ce.Ctx, ce.RoomID, bridgev2.UpdateMatrixRoomIDParams{
		FailIfMXIDSet:    !flags.AllowOverwrite,
		TombstoneOldRoom: true,
		DeleteOldRoom:    true,
		ChatInfo:         info,
		ChatInfoSource:   login,
	})
	if err != nil {
		return err
	}
	if slices.Contains(ce.Bridge.Config.Relay.DefaultRelays, login.ID) {
		err = portal.SetRelay(ce.Ctx, login)
		if err != nil {
			ce.Log.Err(err).Msg("Failed to set relay for topic portal after plumbing")
		}
	}
	return nil
}

func (tc *TelegramClient) createTopicForLink(ctx context.Context, inputPeer *tg.InputPeerChannel, channelID int64, title string) (tg.UpdatesClass, int, error) {
	updates, err := tc.client.API().MessagesCreateForumTopic(ctx, &tg.MessagesCreateForumTopicRequest{
		Peer:     inputPeer,
		Title:    title,
		RandomID: rand.Int64(),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to create Telegram forum topic %q: %w", title, err)
	}
	topicID, err := extractCreatedTopicID(updates, channelID)
	if err != nil {
		return nil, 0, err
	}
	return updates, topicID, nil
}

func extractCreatedTopicID(updates tg.UpdatesClass, channelID int64) (int, error) {
	if short, ok := updates.(*tg.UpdateShortSentMessage); ok && short.ID > 0 {
		return short.ID, nil
	}
	withUpdates, ok := updates.(interface {
		GetUpdates() []tg.UpdateClass
	})
	if !ok {
		return 0, fmt.Errorf("unexpected response type %T from topic creation", updates)
	}
	for _, update := range withUpdates.GetUpdates() {
		if topicID, ok := extractCreatedTopicIDFromUpdate(update, channelID); ok {
			return topicID, nil
		}
	}
	return 0, fmt.Errorf("couldn't find created topic ID in Telegram response")
}

func extractCreatedTopicIDFromUpdate(update tg.UpdateClass, channelID int64) (int, bool) {
	switch typed := update.(type) {
	case *tg.UpdateNewChannelMessage:
		return extractCreatedTopicIDFromMessage(typed.GetMessage(), channelID)
	case *tg.UpdateNewMessage:
		return extractCreatedTopicIDFromMessage(typed.GetMessage(), channelID)
	default:
		return 0, false
	}
}

func extractCreatedTopicIDFromMessage(msg tg.MessageClass, channelID int64) (int, bool) {
	service, ok := msg.(*tg.MessageService)
	if !ok {
		return 0, false
	}
	peer, ok := service.PeerID.(*tg.PeerChannel)
	if !ok || peer.ChannelID != channelID {
		return 0, false
	}
	if _, ok = service.Action.(*tg.MessageActionTopicCreate); !ok {
		return 0, false
	}
	return service.ID, true
}
