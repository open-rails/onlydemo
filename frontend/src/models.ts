export interface AppConfig {
  /** The buyer's country from a trusted edge header, else "". */
  country: string;
  /** ContentKit's app ID, used to form entitlement key prefixes. */
  app_id: string;
}
