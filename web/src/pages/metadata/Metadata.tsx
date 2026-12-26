import { useParams } from "react-router-dom";
import { ArtworkSettings } from "./Artwork";
import { EpisodeOrders } from "./EpisodeOrder";
import { ManualTitles } from "./ManualTitles";
import { resolveMetadataTab } from "./MetadataWorkspace";
import { RatingSources } from "./Ratings";

export default function Metadata() {
  const { tab } = useParams();
  const active = resolveMetadataTab(tab);
  if (active === "ratings") return <RatingSources accountOnIntegrations />;
  if (active === "titles") return <ManualTitles />;
  if (active === "episodes") return <EpisodeOrders />;
  return <ArtworkSettings />;
}
