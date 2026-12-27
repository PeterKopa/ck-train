Feature: Repair a Deployment after maintenance

  @paired-playability
  Scenario Outline: Restore two available portal replicas through <channel>
    Given I started challenge "broken-deployment" through "<channel>"
    And only these checks pass after Start:
      | check ID          |
      | deployment-exists |
      | container-image   |
    When I run these kubectl commands:
      | command |
      | kubectl patch deployment portal -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/replicas","value":2}]' |
    Then verification eventually passes all challenge checks

    Examples:
      | channel |
      | CLI     |
      | GUI     |
