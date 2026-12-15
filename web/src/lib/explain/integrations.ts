import type { Explain } from "./index";

/**
 * Integrations pages (Services: TMDB, language model, Plex and media servers,
 * subtitle providers, SkipDB). Stage B: label, summary, tier and config only.
 * Not keyed here: `enabled`, `apiKey`, `clientId`, `clientSecret`, `username`,
 * `password`, `baseUrl` and `language` because several schema groups or pages
 * reuse them; see the stage B report for the list.
 */
export const entries: Record<string, Explain> = {
  // TMDB: names, dates and what is browsable (schema CATALOG group, CatalogPickers)
  region: {
    label: "Region",
    config: "catalog.region",
    summary: "Two-letter region used for release dates and streaming availability.",
    tier: "essential",
    aliases: ["country", "locale", "where to watch", "release date country"],
    what: "Ether uses this region to pick each title's age rating, so a film shows the certificate your country uses when TMDB has one, and to prefer local alternative titles from that country. If your region has none, Ether tries the US, then keeps another country's rating labelled with its country.",
    impact:
      "Free. A different region can change which rating a title shows, and so which titles a viewer's age limit lets through.",
    bestFor: "Setting it to the country whose age ratings your household follows.",
    suggestion: "Set it to your own country's two-letter code.",
    default: "US.",
  },
  refreshInterval: {
    label: "Refresh every",
    config: "catalog.refreshInterval",
    summary: "How often Ether re-reads title details from TMDB.",
    tier: "more",
    aliases: ["tmdb sync", "update metadata", "stale details", "how often"],
    what: "Sets how often Ether runs its catalogue sync against TMDB, and how old a cached title can get before it is read again. A value of zero or less is treated as 24 hours.",
    impact:
      "Each sync reads TMDB's exports and changed titles in the background. A shorter interval picks up new releases and corrected details sooner but uses more bandwidth and TMDB requests.",
    bestFor: "Shortening it if new releases or fixes reach your libraries too slowly.",
    avoidWhen:
      "Setting it very short on a slow connection, because every run re-reads catalogue data.",
    suggestion: "Leave it at 24 hours. Use Full re-sync when you need an update right now.",
    default: "24 hours.",
    related: ["tmdb-full-resync"],
  },
  includeAdult: {
    label: "Include adult titles",
    config: "catalog.includeAdult",
    summary: "Lets adult titles from TMDB appear in browsing and search.",
    tier: "more",
    aliases: ["nsfw", "porn", "18+", "explicit"],
    what: "When on, Ether also pulls TMDB's adult titles into the catalogue; when off they are left out of the sync. Existing viewer age limits still apply to what each person can see.",
    impact:
      "Adds titles to the catalogue, so syncs download a little more. Turning it on does not remove age-limit filtering for viewers.",
    bestFor: "Households that want adult titles to be findable in Ether.",
    avoidWhen: "A shared server where children browse with no age limit set.",
    suggestion: "Leave it off unless you want adult titles.",
    default: "Off.",
  },
  hideFranchiseCollections: {
    label: "Hide automatic franchise collections",
    config: "catalog.hideFranchiseCollections",
    summary: "Hides the franchise groups Ether builds on its own, such as Zootopia.",
    tier: "more",
    aliases: ["auto collections", "franchise groups", "clutter"],
    what: "Ether builds franchise groups on its own from TMDB, such as the films of one series. When on, those automatic groups are hidden from Plex's Collections tab. Collections you made yourself stay.",
    impact: "No load. Affects only what Plex apps list under Collections.",
    bestFor: "A Collections tab crowded with groups of one or two films.",
    avoidWhen: "You rely on the automatic groups to browse a whole series.",
    suggestion: "Turn on only if the Collections tab feels cluttered.",
    default: "Off, so existing libraries keep their automatic groups.",
  },
  minPopularity: {
    label: "Minimum popularity",
    config: "catalog.minPopularity",
    summary:
      "Titles below this TMDB popularity score are hidden from libraries but stay searchable.",
    tier: "more",
    aliases: ["obscure", "unknown titles", "low popularity", "junk titles"],
    what: "Sets the lowest TMDB popularity score a title needs to be listed in libraries. A title is hidden only if it falls below both this bar and the vote bar. Hidden titles can still be found by search.",
    impact:
      "A higher bar means fewer titles to sync and browse, a smaller database and faster syncs. Changing it re-sorts which titles are listed, which runs in the background.",
    bestFor: "Raising it when libraries fill up with unknown titles.",
    avoidWhen: "Raising it so far that films you want vanish from browsing.",
    suggestion:
      "Leave the Hide obscure titles choice on Some (popularity 5 and 100 votes) unless you have a reason to change it.",
    default: "5.",
    related: ["minVotes", "hide-obscure-titles"],
  },
  minVotes: {
    label: "Minimum votes",
    config: "catalog.minVotes",
    summary:
      "Titles with fewer TMDB votes than this are hidden from libraries but stay searchable.",
    tier: "more",
    aliases: ["obscure", "few votes", "unknown titles", "junk titles"],
    what: "Sets the fewest TMDB votes a title needs to be listed in libraries. A title is hidden only if it falls below both this bar and the popularity bar. Hidden titles can still be found by search.",
    impact:
      "A higher bar means fewer titles to sync and browse. Changing it re-sorts which titles are listed, which runs in the background.",
    bestFor: "Raising it to cut out titles almost nobody has rated.",
    avoidWhen: "Setting it high for new or foreign titles, which collect votes slowly.",
    suggestion: "Leave it at 100 unless you have a reason to change it.",
    default: "100 votes.",
    related: ["minPopularity", "hide-obscure-titles"],
  },
  "hide-obscure-titles": {
    label: "Hide obscure titles",
    config: ["catalog.minPopularity", "catalog.minVotes"],
    summary:
      "Picks how strictly rarely-watched titles are kept out of libraries; hidden titles are still found by search.",
    tier: "more",
    aliases: ["obscure", "unpopular", "junk titles", "rare titles"],
    what: "Chooses how strictly rarely-watched titles are kept out of libraries: Off, Some or Most. Each choice sets both the popularity bar and the vote bar together. Hidden titles are still found by search.",
    impact:
      "Stricter choices list fewer titles, so syncs and browsing are lighter. Even Off keeps a small floor (popularity 2.5, 10 votes), so no setting lists every TMDB title.",
    bestFor: "Some suits most homes. Most suits a server that should list only well-known titles.",
    avoidWhen: "Choosing Most if you look for niche or very new titles by browsing.",
    suggestion: "Use Some.",
    default: "Some (popularity 5, 100 votes).",
    example: "Off is 0 and 0 (with the floor), Some is 5 and 100, Most is 15 and 500.",
    related: ["minPopularity", "minVotes"],
  },
  "tmdb-full-resync": {
    label: "Full re-sync",
    summary: "Re-reads the whole TMDB catalogue and shows the progress.",
    tier: "more",
    aliases: ["resync", "refresh all", "rebuild metadata", "reload tmdb"],
    what: "Starts a catalogue sync now instead of waiting for the next scheduled one, and shows how many titles it has checked. Only one sync can run at a time, and it needs a TMDB key.",
    impact:
      "Reads TMDB for the whole catalogue in the background. Uses bandwidth and TMDB requests until it ends; playback is not affected.",
    bestFor:
      "After changing region, adult titles or the popularity bars, or when new titles are missing.",
    avoidWhen: "Running it repeatedly; the scheduled sync already keeps the catalogue current.",
    suggestion: "Run it only after changing a catalogue setting.",
    related: ["refreshInterval"],
  },

  // Language model
  "llm-provider": {
    label: "Provider",
    config: "llm.provider",
    summary: "Which language model service Ether sends its requests to, or the built-in model.",
    tier: "essential",
    aliases: ["ai", "llm", "openai", "ollama", "chatgpt"],
    what: "Picks the service Ether asks for answers, recaps and translations. Hosted choices are Anthropic, OpenAI, Google, OpenRouter, Groq, xAI, DeepSeek and Mistral, which need an API key. Ollama, LM Studio and Custom run on your own network or any OpenAI-compatible address.",
    impact:
      "With a hosted service, text Ether sends leaves your network and may be billed by that service. A local server keeps it home but uses that machine's CPU or GPU. Nothing is sent while the language model is off.",
    bestFor:
      "A local server for privacy and no per-use fees; a hosted service for the best answers on modest hardware.",
    avoidWhen:
      "Choosing a hosted service if titles or viewing history should never leave your network.",
    suggestion: "Use Ollama if you already run it; otherwise pick one hosted provider.",
    default: "None chosen, and the language model is off.",
    related: ["llm-endpoint-url", "llm-model"],
  },
  "llm-endpoint-url": {
    label: "Endpoint URL",
    config: "llm.baseUrl",
    summary: "Address of a local language model server. Empty uses the provider's own address.",
    tier: "essential",
    aliases: ["ollama", "local ai", "lm studio", "api url", "base url"],
    what: "Where Ether reaches your own language model server, for example Ollama's default http://localhost:11434/v1. Only Ollama, LM Studio and Custom use it, and Custom requires it. Hosted providers ignore it and use their own address.",
    impact:
      "None until a feature calls the model. If the address is wrong or unreachable, language features return no result.",
    bestFor: "Local servers on another machine, or a custom OpenAI-compatible service.",
    avoidWhen: "Using a hosted provider, where it has no effect.",
    suggestion:
      "Leave it empty for Ollama or LM Studio on the Ether machine. Otherwise enter the full address including /v1.",
    default: "Empty, which uses the provider's usual address.",
    related: ["llm-provider"],
  },
  "llm-model": {
    label: "Model",
    config: "llm.model",
    summary: "The model Ether asks for answers and translations.",
    tier: "essential",
    aliases: ["gpt", "ai model", "llama", "chat model"],
    what: "Names the model Ether asks for answers and translations. The language model counts as ready only when it is switched on and an address and a model are set. A provider with no built-in address needs the address typed in.",
    impact:
      "Larger models answer better but are slower, and cost more on hosted services or need more memory on a local server.",
    bestFor:
      "A model that follows instructions and returns clean JSON, since search and translations depend on it.",
    avoidWhen: "Picking a model that cannot chat, such as an embedding or image-only model.",
    suggestion:
      "Copy the exact model name from your provider's list (OpenRouter names look like vendor/model).",
    default: "Empty.",
    related: ["llm-provider"],
  },
  "llm-speech-endpoint": {
    label: "Speech-to-text endpoint",
    config: "llm.speechBaseUrl",
    summary: "Address of a Whisper-compatible server that turns audio into subtitles.",
    tier: "more",
    aliases: ["whisper", "transcribe", "speech to text", "stt"],
    what: "Address of a Whisper-compatible transcription server. Subtitles from audio work only when this and the speech model are both set. It does not depend on the main language model.",
    impact:
      "The audio of a title is sent to this address, so a hosted server sends it off your network.",
    bestFor: "A Whisper server on your own network.",
    avoidWhen: "You do not use Subtitles from the audio.",
    default: "Empty.",
    related: ["llm-speech-model", "speechApiKey", "llm-speech"],
  },
  "llm-speech-model": {
    label: "Speech-to-text model",
    config: "llm.speechModel",
    summary: "The transcription model that server offers, such as whisper-1.",
    tier: "more",
    aliases: ["whisper", "whisper-1", "transcription"],
    what: "The transcription model name on the speech server, such as whisper-1. Subtitles from audio work only when this and the speech address are both set.",
    bestFor: "Matching the exact model name your speech server lists.",
    default: "Empty.",
    related: ["llm-speech-endpoint", "speechApiKey", "llm-speech"],
  },
  speechApiKey: {
    label: "Speech-to-text API key",
    config: "llm.speechApiKey",
    summary: "Key for the speech-to-text server. Leave empty when it does not ask for one.",
    tier: "more",
    aliases: ["whisper key", "stt key", "api token"],
    what: "Key Ether sends to the speech-to-text server. Leave it empty for a server that does not ask for one.",
    avoidWhen: "Your speech server runs on your own network with no login.",
    default: "Empty.",
    related: ["llm-speech-endpoint", "llm-speech-model"],
  },
  "llm-natural-search": {
    label: "Natural-language search",
    summary: "Viewers can search with a sentence, such as 90s heist movies.",
    tier: "essential",
    aliases: ["ai search", "semantic search", "search by sentence", "describe a movie"],
    what: "Lets viewers search with a sentence. Ether asks the language model for matching titles, then looks each one up in the real catalogue so nothing invented is shown. When it is off, fails or finds nothing, ordinary search is used. Adult titles and titles above the viewer's age limit are removed.",
    impact:
      "Each new phrase costs one model call, then the answer is cached. A hosted provider may charge for it, and a local model uses CPU or GPU while it answers.",
    bestFor: "Households who search by description more than by name.",
    avoidWhen:
      "No language model is connected, or you do not want search phrases sent to a hosted service.",
    suggestion: "Turn on once a provider and model work.",
    related: ["llm-provider", "llm-model"],
  },
  "llm-recaps": {
    label: "Recaps",
    summary: "Viewers get a short previously-on summary of episodes they have already finished.",
    tier: "essential",
    aliases: ["previously on", "catch up", "episode summary", "ai summary"],
    what: "Gives a viewer a short previously-on summary, up to 150 words. It uses only the overviews of episodes that viewer has already watched, never later episodes, so it should not spoil.",
    impact:
      "One model call per viewer and episode set, then cached. A hosted provider may charge for it.",
    bestFor: "Shows people return to after a long break.",
    avoidWhen:
      "Episode overviews are missing for your shows, since there is then nothing to summarise.",
    related: ["llm-provider", "llm-model"],
  },
  "llm-subtitle-translate": {
    label: "Translate subtitles",
    summary: "Turns a subtitle track the title already has into another language.",
    tier: "essential",
    aliases: ["translation", "wrong language", "subs", "translate subs"],
    what: "Adds a translated subtitle choice when a viewer searches subtitles. The translation runs only when a viewer picks it, from a subtitle the title already has, and is then cached for everyone. Nothing runs on a timer.",
    impact:
      "One model call, or a few, per translated subtitle, then cached. A hosted provider may charge for it, and a local model can take a while on a long film.",
    bestFor: "Households who often lack subtitles in a language.",
    avoidWhen: "A provider and model are not connected yet, since nothing will be offered.",
    related: ["llm-provider", "llm-model", "llm-speech"],
  },
  "llm-speech": {
    label: "Subtitles from the audio",
    summary: "Writes timed subtitles by listening to the audio.",
    tier: "essential",
    aliases: ["whisper", "transcribe", "no subtitles", "generate subs", "speech to text"],
    what: "Adds a from-the-audio subtitle choice when a viewer searches subtitles. Only when a viewer picks it, Ether extracts the title's audio and sends it to the speech server to be written as timed subtitles. Nothing runs on a timer.",
    impact:
      "Uses server CPU to extract audio, sends the audio to the speech server, and takes time on a long film. A hosted speech server sends the audio off your network.",
    bestFor: "Titles with no subtitles at all.",
    avoidWhen: "No speech server is set; the choice is then not offered.",
    related: ["llm-speech-endpoint", "llm-speech-model", "speechApiKey"],
  },
  "llm-overview": {
    label: "Translate descriptions",
    summary: "Translates a title's overview and tagline into the viewer's language.",
    tier: "essential",
    aliases: ["translate synopsis", "plot translation", "localized description", "tagline"],
    what: "Translates a title's description and tagline into the viewer's language when that differs from the title's own. Title pages translate on first view and then cache the result. Library rows only show translations that already exist and never call the model.",
    impact:
      "One model call per title and language, then cached. Hosted providers may charge for it.",
    bestFor: "Households whose viewers read a language other than the catalogue's.",
    avoidWhen: "Everyone reads the catalogue language, where it does nothing.",
    related: ["llm-provider", "llm-model"],
  },

  // Subtitle providers and SkipDB
  automaticPreferred: {
    label: "Download a subtitle automatically when playback starts",
    config: "openSubtitles.automaticPreferred",
    summary:
      "Looks up each missing preferred subtitle language after playback starts. Counts toward the daily quota.",
    tier: "more",
    aliases: ["auto subs", "opensubtitles", "download subs", "missing subtitles"],
    what: "When playback starts, Ether looks for a subtitle in each of the viewer's preferred languages that the title lacks and downloads it from OpenSubtitles. It does this only for real playback and skips viewers who chose a subtitle by hand. Ether downloads at most one per viewer, title and language.",
    impact:
      "Each download counts toward OpenSubtitles' daily quota, so a busy household can reach it. The lookup runs in the background and does not delay start.",
    bestFor: "Households whose files rarely include their languages.",
    avoidWhen: "You are on a free OpenSubtitles quota with many viewers.",
    suggestion:
      "Turn on if viewers often start titles with no subtitle in their language; leave off otherwise.",
    default: "Off.",
  },
  skipDb: {
    label: "Look up SkipDB",
    config: "markers.skipDb",
    summary: "Asks SkipDB for intro and credits markers the plugins and TheIntroDB do not have.",
    tier: "essential",
    aliases: ["skip intro", "skip credits", "intro markers", "skip recap"],
    what: "Ether asks SkipDB, by title and episode, for intro and credits time ranges that other sources lack. Found ranges are cached, so skip buttons can appear. Reads need no key.",
    impact:
      "Small background requests for titles that have an IMDb ID and a known runtime; results are cached, so each title is asked about once per cache period.",
    bestFor: "Titles where TheIntroDB or your plugins have no markers.",
    avoidWhen: "You do not want title IDs sent to an outside service.",
    suggestion: "Turn on if you use skip buttons.",
    default: "Off.",
    related: ["skipDbApiKey"],
  },
  skipDbApiKey: {
    label: "Optional SkipDB key",
    config: "markers.skipDbApiKey",
    summary: "A SkipDB key, if you have one, for lookups beyond the public limit.",
    tier: "more",
    aliases: ["skipdb token", "skip intro key", "rate limit"],
    what: "A SkipDB key Ether sends with its lookups. It is optional because SkipDB reads need no key.",
    avoidWhen: "You have no key.",
    default: "Empty.",
    related: ["skipDb"],
  },

  // Plex and media servers: one row per connected server (object fields)
  "media-server-step-aside": {
    label: "Step aside for titles on this server",
    summary:
      "Hides movies this server already has from apps; a show stays until the server has every aired episode.",
    what: "When this server already has a movie, Ether hides its copy from the apps of this server type, so people see one copy. A show stays visible until this server has every aired episode. Titles a viewer has started or is watching on Ether stay visible and playable.",
    impact:
      "Ether checks the server's contents regularly. Hidden titles cannot be found in those apps until the server loses them.",
    bestFor: "Running Ether beside a server that holds part of your library.",
    avoidWhen: "You want Ether's copy to show even when the server has the same title.",
  },
  "plex-server-step-aside": {
    label: "Step aside for titles on this server",
    summary:
      "Hides movies this Plex server already has from Plex apps; a show stays until the server has every aired episode.",
    what: "When this Plex server already has a movie, Ether hides its copy from Plex apps, so people see one copy. A show stays visible until this server has every aired episode. Titles a viewer has started or is watching on Ether stay visible and playable.",
    impact:
      "Ether checks the server's contents regularly. The row shows how many movies, shows and episodes are stepped aside.",
    bestFor: "A household with its own Plex server beside Ether.",
    avoidWhen: "You want Ether's copy to show even when this server has the same title.",
  },
  "plex-server-shares-uplink": {
    label: "Shares this server's internet connection",
    summary: "Counts this Plex server's remote streams against Ether's configured upload speed.",
    what: "Ether polls this Plex server every 15 seconds for its remote streams and counts their bandwidth against your configured upload speed, together with Ether's own streams. Only servers marked this way are polled.",
    impact:
      "One small request to the server every 15 seconds. If the server cannot be reached, Ether stops counting it rather than blocking streams.",
    bestFor: "A Plex server on the same internet connection as Ether.",
    avoidWhen:
      "The server is on a different connection, since its streams would use up your allowance wrongly.",
    suggestion: "Turn on for any Plex server behind the same home connection.",
  },
  "plex-server-person": {
    label: "Plex account",
    summary:
      "One person on this server, with the Ether viewer they sync with and when the last sync ran.",
    what: "Links one account on this Plex server to an Ether viewer and keeps watch history in step: reading it from the server, sending Ether's to it, or both. It repeats every set number of minutes. The row shows the last read, last send and next run.",
  },
};
