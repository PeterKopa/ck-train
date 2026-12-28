Feature: Repair a Service selector mismatch

  @paired-playability
  Scenario Outline: Repair the existing web Service through <channel>
    Given I started challenge "broken-service-selector" through "<channel>"
    And only these checks pass after Start:
      | check ID          |
      | deployment-exists |
      | service-exists    |
      | deployment-label  |
      | service-port      |
    When I run these kubectl commands:
      | command |
      | kubectl patch service web -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/selector/app","value":"web"}]' |
    Then verification eventually passes all challenge checks

    Examples:
      | channel |
      | CLI     |
      | GUI     |
