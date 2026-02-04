# Telegram Bot - Koyeb Deployment

## Features
- 🔍 Search data by domain/email
- 📤 Upload data files (supports Pixeldrain, transfer.sh, MEGA, direct links)
- 🔐 Credential checker (Hotmail, ABV.bg)
- 📧 Inbox reader
- 🎯 Default domain search
- 📊 Statistics
- 🌐 Proxy support
- 🔍 Google dorking

## Deploy to Koyeb

### Option 1: Deploy from GitHub
1. Push this code to a GitHub repository
2. Go to Koyeb Dashboard
3. Create new App → GitHub
4. Select your repository
5. Set environment variable: `TELEGRAM_BOT_TOKEN=your_bot_token`
6. Deploy

### Option 2: Deploy with Docker
1. Build: `docker build -t telegram-bot .`
2. Push to registry
3. Deploy on Koyeb with Docker image

## Environment Variables
- `TELEGRAM_BOT_TOKEN` - Your Telegram bot token (required)

## Commands
- `/start` - Start the bot
- `/search` - Search database
- `/single` - Single credential search
- `/default` - Search default domains
- `/upload` - Upload data
- `/checker` - Credential checker
- `/stats` - View statistics
- `/help` - Show all commands

## Data Upload
The bot supports uploading data from:
- Pixeldrain links
- transfer.sh links
- MEGA links
- Direct file upload
- URL to text file

## Notes
- Data is stored in `data.txt`
- Search index stored in `index.db` (SQLite)
- Results saved in `results/` folder
